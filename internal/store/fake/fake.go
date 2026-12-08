// Package fake is an in-memory store.Reader for tests and local development.
//
// It imitates the paging semantics of the future DynamoDB implementation:
// results are ordered by a key, a cursor is the last returned key, cursors are
// bound to the query (method, machine and filter) that produced them, and
// Limit is validated. Every call is recorded so tests can assert how many
// paginated queries a handler performed and with which limit.
package fake

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// Call is one recorded data-layer call.
type Call struct {
	Method    string
	MachineID string
	Filter    any // the filter struct passed, if any
	Page      store.PageRequest
}

// Paginated reports whether the call was a paginated list query (as opposed to
// a bounded point read such as GetMachine, ListGroups, one registry item,
// FindRules, a GetItem per rule type, or MachineUnknown, one Query of at most
// 1,000 markers; or ExportGlobalRules, which pages on its own up to its cap
// and takes no page request).
func (c Call) Paginated() bool {
	switch c.Method {
	case "GetMachine", "ListGroups", "GlobalClientMode", "GlobalConfig", "FleetSummary", "FleetHealthConfig", "MachineUnknown",
		"FindRules", "ExportGlobalRules":
		return false
	}
	return true
}

// Store is an in-memory store.Reader. The zero value is not usable; use New.
type Store struct {
	mu           sync.Mutex
	machines     map[string]store.Machine
	syncStates   map[string]store.SyncState
	configs      map[string]store.Config
	globalConfig store.Config
	tempModes    map[string]tempMode
	cleanSyncs   map[string]bool
	globalRules  map[string]store.Rule
	machineRules map[string]map[string]store.Rule
	groups       map[string]store.Group
	groupRules   map[string]map[string]store.Rule
	machineGrps  map[string]machineGroups
	execEvents   []store.ExecutionEvent
	faaEvents    []store.FileAccessEvent
	topLists     map[store.TopFilter]topList
	// fleetPointer is the ID of the latest snapshot in fleetSnapshots, "" until
	// the first SetFleetSnapshot.
	fleetSnapshots map[string]*fleetSnapshot
	fleetPointer   string
	fleetConfig    store.FleetHealthConfig
	// fleetRunRequested is when RequestFleetRun last accepted a request: the
	// marker item of the DynamoDB store.
	fleetRunRequested time.Time
	// rankerRunRequested is the same for RequestRankerRun, a marker of its
	// own.
	rankerRunRequested time.Time
	unknownCounts      map[string]store.UnknownCounts
	unknownBinaries    map[string][]store.UnknownBinary

	calls []Call
	err   error
	audit []store.AuditEntry

	// cursors authenticates page cursors with a per-store key, as the real
	// implementation will with a key derived from the application secret.
	cursors *store.CursorCodec
}

var _ store.Reader = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	codec, err := store.NewCursorCodec(store.RandomCursorKey())
	if err != nil {
		panic(err)
	}
	return &Store{
		cursors:      codec,
		globalConfig: store.Config{ClientMode: store.ClientModeMonitor},
		machines:     map[string]store.Machine{},
		syncStates:   map[string]store.SyncState{},
		configs:      map[string]store.Config{},
		tempModes:    map[string]tempMode{},
		cleanSyncs:   map[string]bool{},
		globalRules:  map[string]store.Rule{},
		machineRules: map[string]map[string]store.Rule{},
		groups:       map[string]store.Group{},
		groupRules:   map[string]map[string]store.Rule{},
		machineGrps:  map[string]machineGroups{},
		topLists:     map[store.TopFilter]topList{},

		fleetSnapshots:  map[string]*fleetSnapshot{},
		unknownCounts:   map[string]store.UnknownCounts{},
		unknownBinaries: map[string][]store.UnknownBinary{},
	}
}

// AddMachine inserts or replaces a machine's sensor data.
func (s *Store) AddMachine(m store.Machine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machines[m.MachineID] = m
}

// SetSyncState inserts or replaces a machine's sync state.
func (s *Store) SetSyncState(machineID string, st store.SyncState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncStates[machineID] = st
}

// SetConfiguredClientMode sets the client mode a machine's config sets ("" to
// follow the global config), keeping its other settings.
func (s *Store) SetConfiguredClientMode(machineID string, mode store.ClientMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.configs[machineID]
	c.Exists = true
	c.ClientMode = mode
	s.configs[machineID] = c
}

// SetMachineConfig replaces a machine's own config, including its client mode.
func (s *Store) SetMachineConfig(machineID string, c store.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs[machineID] = c
}

// SetGlobalClientMode sets the global config's client mode, keeping its other
// settings. A new store has no global config and MONITOR, which Rudolph sends
// then.
func (s *Store) SetGlobalClientMode(mode store.ClientMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalConfig.Exists = true
	s.globalConfig.ClientMode = mode
}

// SetGlobalConfig replaces the global config.
func (s *Store) SetGlobalConfig(c store.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalConfig = c
}

// GlobalClientMode implements store.MachineReader.
func (s *Store) GlobalClientMode(context.Context) (store.ClientMode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "GlobalClientMode"}); err != nil {
		return "", err
	}
	return s.globalConfig.ClientMode, nil
}

// GlobalConfig implements store.MachineReader.
func (s *Store) GlobalConfig(context.Context) (store.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "GlobalConfig"}); err != nil {
		return store.Config{}, err
	}
	return s.globalConfig, nil
}

type topList struct {
	generatedAt time.Time
	items       []store.TopBinary
}

type tempMode struct {
	mode  store.ClientMode
	until time.Time
}

// SetTemporaryClientMode sets a machine config's temporary client mode and
// when it ends ("" or a zero until removes it, as Rudolph ignores an expiry
// of 0). until may be past, like an ended mode Rudolph leaves on the row.
func (s *Store) SetTemporaryClientMode(machineID string, mode store.ClientMode, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode == "" || until.IsZero() {
		delete(s.tempModes, machineID)
		return
	}
	s.tempModes[machineID] = tempMode{mode: mode, until: until}
}

// SetCleanSyncRequested sets a machine config's CleanSync flag.
func (s *Store) SetCleanSyncRequested(machineID string, requested bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanSyncs[machineID] = requested
}

// AddGlobalRule inserts or replaces a global rule (keyed by type+identifier).
func (s *Store) AddGlobalRule(r store.Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalRules[ruleKey(r)] = r
}

// AddMachineRule inserts or replaces a machine-specific rule.
func (s *Store) AddMachineRule(machineID string, r store.Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.machineRules[machineID] == nil {
		s.machineRules[machineID] = map[string]store.Rule{}
	}
	s.machineRules[machineID][ruleKey(r)] = r
}

type machineGroups struct {
	assigned, reported, reportedAsSent []string
}

// AddGroup inserts or replaces a registered group.
func (s *Store) AddGroup(g store.Group) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups[g.Name] = g
}

// AddGroupRule inserts or replaces a rule of a group.
func (s *Store) AddGroupRule(group string, r store.Rule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groupRules[group] == nil {
		s.groupRules[group] = map[string]store.Rule{}
	}
	s.groupRules[group][ruleKey(r)] = r
}

// SetMachineGroups sets a Mac's assigned groups, its reported groups that
// count, and the groups Santa reported as sent.
func (s *Store) SetMachineGroups(machineID string, assigned, reported, reportedAsSent []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machineGrps[machineID] = machineGroups{
		assigned:       slices.Sorted(slices.Values(assigned)),
		reported:       slices.Sorted(slices.Values(reported)),
		reportedAsSent: slices.Clone(reportedAsSent),
	}
}

// AddExecutionEvent appends an execution event.
func (s *Store) AddExecutionEvent(e store.ExecutionEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execEvents = append(s.execEvents, e)
}

// AddFileAccessEvent appends a file access event.
func (s *Store) AddFileAccessEvent(e store.FileAccessEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faaEvents = append(s.faaEvents, e)
}

// SetError makes every subsequent read fail with err (nil clears it).
func (s *Store) SetError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// Calls returns a copy of the recorded calls.
func (s *Store) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// ResetCalls forgets recorded calls.
func (s *Store) ResetCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func (s *Store) record(c Call) error {
	s.calls = append(s.calls, c)
	return s.err
}

// ListMachines implements store.MachineReader.
func (s *Store) ListMachines(_ context.Context, f store.MachineFilter, p store.PageRequest) (store.Page[store.Machine], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListMachines", Filter: f, Page: p}); err != nil {
		return store.Page[store.Machine]{}, err
	}
	// Matches the DynamoDB reader: serials and hostnames compare without case,
	// a prefix that is only spaces is no filter, and a Mac is listed by serial
	// only if it has one and by hostname only if it has one.
	f = store.MachineFilter{
		SerialPrefix:   strings.ToUpper(strings.TrimSpace(f.SerialPrefix)),
		HostnamePrefix: strings.ToLower(strings.TrimSpace(f.HostnamePrefix)),
	}
	if f.SerialPrefix != "" && f.HostnamePrefix != "" {
		return store.Page[store.Machine]{}, fmt.Errorf("%w: filter by serial or hostname, not both", store.ErrInvalidArgument)
	}
	var keyed []keyedItem[store.Machine]
	for _, m := range s.machines {
		var k string
		switch {
		case f.HostnamePrefix == "":
			serialKey := strings.ToUpper(strings.TrimSpace(m.SerialNum))
			if serialKey == "" || !strings.HasPrefix(serialKey, f.SerialPrefix) {
				continue
			}
			k = serialKey + "\x00" + m.MachineID
		default:
			hostnameKey := strings.ToLower(strings.TrimSpace(m.Hostname))
			if hostnameKey == "" || !strings.HasPrefix(hostnameKey, f.HostnamePrefix) {
				continue
			}
			k = hostnameKey + "\x00" + m.MachineID
		}
		keyed = append(keyed, keyedItem[store.Machine]{key: k, item: m})
	}
	return paginate(s.cursors, keyed, fingerprint("ListMachines", "", f), p)
}

// GetMachine implements store.MachineReader.
func (s *Store) GetMachine(_ context.Context, machineID string) (store.MachineDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "GetMachine", MachineID: machineID}); err != nil {
		return store.MachineDetail{}, err
	}
	m, ok := s.machines[machineID]
	if !ok {
		return store.MachineDetail{}, store.ErrNotFound
	}
	tm := s.tempModes[machineID]
	d := store.MachineDetail{
		Machine:                  m,
		Config:                   s.configs[machineID],
		ConfiguredClientMode:     s.configs[machineID].ClientMode,
		TemporaryClientMode:      tm.mode,
		TemporaryClientModeUntil: tm.until,
		CleanSyncRequested:       s.cleanSyncs[machineID],
	}
	if g, ok := s.machineGrps[machineID]; ok {
		d.AssignedGroups = slices.Clone(g.assigned)
		d.ReportedGroups = slices.Clone(g.reported)
		d.ReportedAsSent = slices.Clone(g.reportedAsSent)
	}
	if st, ok := s.syncStates[machineID]; ok {
		d.Sync = &st
	}
	return d, nil
}

// ListMachineRules implements store.MachineReader.
func (s *Store) ListMachineRules(_ context.Context, machineID string, p store.PageRequest) (store.Page[store.Rule], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListMachineRules", MachineID: machineID, Page: p}); err != nil {
		return store.Page[store.Rule]{}, err
	}
	var keyed []keyedItem[store.Rule]
	for k, r := range s.machineRules[machineID] {
		keyed = append(keyed, keyedItem[store.Rule]{key: k, item: r})
	}
	return paginate(s.cursors, keyed, fingerprint("ListMachineRules", machineID, nil), p)
}

// ListGlobalRules implements store.RuleReader.
func (s *Store) ListGlobalRules(_ context.Context, f store.RuleFilter, p store.PageRequest) (store.Page[store.Rule], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListGlobalRules", Filter: f, Page: p}); err != nil {
		return store.Page[store.Rule]{}, err
	}
	var keyed []keyedItem[store.Rule]
	for k, r := range s.globalRules {
		if (f.RuleType != "" && r.RuleType != f.RuleType) || (f.Policy != "" && r.Policy != f.Policy) {
			continue
		}
		keyed = append(keyed, keyedItem[store.Rule]{key: k, item: r})
	}
	return paginate(s.cursors, keyed, fingerprint("ListGlobalRules", "", f), p)
}

// FindRules implements store.RuleReader with the store's own check
// (rudolphrules.CheckFind), so the fake refuses what DynamoDB's refuses. The
// machine ID is matched as given, like the MachineRules#<id> partition.
func (s *Store) FindRules(_ context.Context, target store.RuleTarget, ruleType store.RuleType, identifier string) ([]store.Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "FindRules", MachineID: target.MachineID, Filter: store.Rule{RuleType: ruleType, Identifier: identifier}}); err != nil {
		return nil, err
	}
	target, finds, err := rudolphrules.CheckFind(target, ruleType, identifier)
	if err != nil {
		return nil, err
	}
	rules := s.globalRules
	if target.Kind == store.TargetMachine {
		rules = s.machineRules[target.MachineID]
	}
	var found []store.Rule
	for _, f := range finds {
		if r, ok := rules[ruleKey(store.Rule{RuleType: f.RuleType, Identifier: identifier})]; ok {
			found = append(found, r)
		}
	}
	return found, nil
}

// ExportGlobalRules implements store.RuleReader. The rules come in the order
// of their DynamoDB sort keys (Binary#, CDHash#, Cert#, SigningID#, TeamID#,
// then the identifier), not of the fake's own keys, because the export's
// order is part of the file and the download is compared with Rudolph's byte
// for byte.
func (s *Store) ExportGlobalRules(_ context.Context, max int) ([]store.Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ExportGlobalRules", Filter: max}); err != nil {
		return nil, err
	}
	if max < 1 {
		return nil, store.Invalid("export of at most %d rules", max)
	}
	if len(s.globalRules) > max {
		return nil, store.ErrTooManyRules
	}
	type keyed struct {
		sortKey string
		rule    store.Rule
	}
	all := make([]keyed, 0, len(s.globalRules))
	size := 0
	for _, r := range s.globalRules {
		rt, err := rudolphrules.RuleType(r.RuleType)
		if err != nil {
			return nil, fmt.Errorf("fake: exporting rule %q: %w", r.Identifier, err)
		}
		if !slices.Contains(store.Policies, r.Policy) {
			return nil, fmt.Errorf("fake: exporting rule %q: unknown policy %q", r.Identifier, r.Policy)
		}
		if size += store.ExportSize(r); size > store.MaxExportBytes {
			return nil, store.ErrTooManyRules
		}
		all = append(all, keyed{rudolphrules.SortKey(rt, r.Identifier), r})
	}
	slices.SortFunc(all, func(a, b keyed) int { return strings.Compare(a.sortKey, b.sortKey) })
	out := make([]store.Rule, len(all))
	for i, k := range all {
		out[i] = k.rule
	}
	return out, nil
}

// ListGroups implements store.GroupReader.
func (s *Store) ListGroups(context.Context) ([]store.Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListGroups"}); err != nil {
		return nil, err
	}
	groups := make([]store.Group, 0, len(s.groups))
	for _, g := range s.groups {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b store.Group) int { return strings.Compare(a.Name, b.Name) })
	return groups, nil
}

// ListGroupRules implements store.GroupReader.
func (s *Store) ListGroupRules(_ context.Context, group string, p store.PageRequest) (store.Page[store.Rule], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListGroupRules", Filter: group, Page: p}); err != nil {
		return store.Page[store.Rule]{}, err
	}
	var keyed []keyedItem[store.Rule]
	for k, r := range s.groupRules[group] {
		keyed = append(keyed, keyedItem[store.Rule]{key: k, item: r})
	}
	return paginate(s.cursors, keyed, fingerprint("ListGroupRules", "", group), p)
}

// ListGroupMembers implements store.GroupReader, deriving the members from
// SetMachineGroups' assigned and reported lists, as Rudolph's member rows
// mirror each Mac's groups item.
func (s *Store) ListGroupMembers(_ context.Context, group string, f store.GroupMemberFilter, p store.PageRequest) (store.Page[store.GroupMember], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListGroupMembers", Filter: f, Page: p}); err != nil {
		return store.Page[store.GroupMember]{}, err
	}
	var keyed []keyedItem[store.GroupMember]
	for id, g := range s.machineGrps {
		m := store.GroupMember{Assigned: slices.Contains(g.assigned, group), Reported: slices.Contains(g.reported, group)}
		if !m.Assigned && (!m.Reported || f.AssignedOnly) {
			continue
		}
		var ok bool
		if m.Machine, ok = s.machines[id]; !ok {
			m.Machine = store.Machine{MachineID: id}
		}
		keyed = append(keyed, keyedItem[store.GroupMember]{key: id, item: m})
	}
	return paginate(s.cursors, keyed, fingerprint("ListGroupMembers", group, f), p)
}

// ListExecutionEvents implements store.EventReader. Like the DynamoDB reader,
// which has one key per filter, it refuses more than one filter at once.
func (s *Store) ListExecutionEvents(_ context.Context, f store.EventFilter, p store.PageRequest) (store.Page[store.ExecutionEvent], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListExecutionEvents", Filter: f, Page: p}); err != nil {
		return store.Page[store.ExecutionEvent]{}, err
	}
	set := 0
	for _, v := range []string{f.MachineID, string(f.Decision), f.TeamID} {
		if v != "" {
			set++
		}
	}
	if set > 1 {
		return store.Page[store.ExecutionEvent]{}, fmt.Errorf("%w: filter events by machine, decision or team ID, one at a time", store.ErrInvalidArgument)
	}
	var keyed []keyedItem[store.ExecutionEvent]
	for i, e := range s.execEvents {
		if (f.MachineID != "" && e.MachineID != f.MachineID) ||
			(f.Decision != "" && e.Decision != f.Decision) ||
			(f.TeamID != "" && e.TeamID != f.TeamID) {
			continue
		}
		k := fmt.Sprintf("%020d|%08d", uint64(math.MaxInt64-e.ExecutionTime.UnixNano()), i)
		keyed = append(keyed, keyedItem[store.ExecutionEvent]{key: k, item: e})
	}
	return paginate(s.cursors, keyed, fingerprint("ListExecutionEvents", "", f), p)
}

// SetTopList stores the list Rudolph's ranker would have computed for a kind
// and window, in rank order, replacing any earlier one.
func (s *Store) SetTopList(kind store.TopKind, windowDays int, generatedAt time.Time, items []store.TopBinary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.topLists[store.TopFilter{Kind: kind, WindowDays: windowDays}] = topList{
		generatedAt: generatedAt,
		items:       append([]store.TopBinary(nil), items...),
	}
}

// TopBinaries implements store.EventReader, serving the list set with
// SetTopList in its stored order. A list never set has not been computed:
// empty, with a zero GeneratedAt.
func (s *Store) TopBinaries(_ context.Context, f store.TopFilter, p store.PageRequest) (store.TopList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "TopBinaries", Filter: f, Page: p}); err != nil {
		return store.TopList{}, err
	}
	if err := f.Validate(); err != nil {
		return store.TopList{}, err
	}
	l := s.topLists[f]
	keyed := make([]keyedItem[store.TopBinary], 0, len(l.items))
	for i, b := range l.items {
		keyed = append(keyed, keyedItem[store.TopBinary]{key: fmt.Sprintf("%06d", i+1), item: b})
	}
	page, err := paginate(s.cursors, keyed, fingerprint("TopBinaries", "", f), p)
	if err != nil {
		return store.TopList{}, err
	}
	// paginate never hands out a cursor to an empty page, so an empty page here
	// means the list was replaced by a shorter one: the fake's stand-in for the
	// cursor's snapshot having expired.
	if p.Cursor != "" && len(page.Items) == 0 {
		return store.TopList{}, store.ErrInvalidCursor
	}
	return store.TopList{Items: page.Items, NextCursor: page.NextCursor, GeneratedAt: l.generatedAt}, nil
}

// ListFileAccessEvents implements store.EventReader.
func (s *Store) ListFileAccessEvents(_ context.Context, f store.FileAccessEventFilter, p store.PageRequest) (store.Page[store.FileAccessEvent], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.record(Call{Method: "ListFileAccessEvents", Filter: f, Page: p}); err != nil {
		return store.Page[store.FileAccessEvent]{}, err
	}
	var keyed []keyedItem[store.FileAccessEvent]
	for i, e := range s.faaEvents {
		if (f.MachineID != "" && e.MachineID != f.MachineID) || (f.Decision != "" && e.Decision != f.Decision) {
			continue
		}
		k := fmt.Sprintf("%020d|%08d", uint64(math.MaxInt64-e.AccessTime.UnixNano()), i)
		keyed = append(keyed, keyedItem[store.FileAccessEvent]{key: k, item: e})
	}
	return paginate(s.cursors, keyed, fingerprint("ListFileAccessEvents", "", f), p)
}

func ruleKey(r store.Rule) string {
	return string(r.RuleType) + "#" + r.Identifier
}

type keyedItem[T any] struct {
	key  string
	item T
}

func fingerprint(method, machineID string, filter any) string {
	return fmt.Sprintf("%s|%s|%#v", method, machineID, filter)
}

func paginate[T any](codec *store.CursorCodec, items []keyedItem[T], query string, p store.PageRequest) (store.Page[T], error) {
	if p.Limit < 1 || p.Limit > store.MaxPageSize {
		return store.Page[T]{}, fmt.Errorf("%w: limit %d outside 1..%d", store.ErrInvalidArgument, p.Limit, store.MaxPageSize)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })

	start := 0
	if p.Cursor != "" {
		after, err := codec.Decode(query, p.Cursor)
		if err != nil {
			return store.Page[T]{}, err
		}
		start = sort.Search(len(items), func(i int) bool { return items[i].key > after })
	}

	end := min(start+p.Limit, len(items))
	page := store.Page[T]{Items: make([]T, 0, end-start)}
	for _, it := range items[start:end] {
		page.Items = append(page.Items, it.item)
	}
	if end < len(items) {
		cursor, err := codec.Encode(query, items[end-1].key)
		if err != nil {
			return store.Page[T]{}, err
		}
		page.NextCursor = cursor
	}
	return page, nil
}
