package dynamo

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/airbnb/rudolph/pkg/clock"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/turquoise-turtle/rudolph-web/internal/store"
	"github.com/turquoise-turtle/rudolph-web/internal/store/rudolphrules"
)

// ReadAPI is the DynamoDB calls the reader makes: every page is a bounded
// Query, the top lists (their pointer) and the group registry are read with
// GetItem, and a page of a group's members reads its Macs' sensor data with
// one BatchGetItem, so the deployment grants dynamodb:Query, dynamodb:GetItem
// and dynamodb:BatchGetItem and nothing else.
type ReadAPI interface {
	Query(ctx context.Context, in *dynamodb.QueryInput, optFns ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	BatchGetItem(ctx context.Context, in *dynamodb.BatchGetItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error)
}

// Options configures New.
type Options struct {
	Client ReadAPI
	// Table is Rudolph's single table.
	Table string
	// EventsTable is Rudolph's events table of executions, file access events
	// and top lists (docs/events-table.md in Rudolph). Empty means the
	// deployment has none, and the event readers answer store.ErrUnavailable.
	EventsTable string
	// Cursors signs pagination cursors. Every instance serving the same users
	// must share the key, or a cursor issued by one is refused by another.
	Cursors *store.CursorCodec
	// Now decides whether a rule's expiry has passed; time.Now if nil.
	Now func() time.Time
	// Logger records rows the reader skips; slog.Default() if nil.
	Logger *slog.Logger

	// Region is the AWS region of the table, for the Rudolph client the
	// writer creates on its first write. Empty takes it from Client when that
	// is the AWS SDK's *dynamodb.Client.
	Region string
	// RudolphClient, when set, is used for writes instead of the client the
	// writer creates with Rudolph's dynamodb.GetClient.
	RudolphClient RudolphClient
}

// Store reads Rudolph's table. It implements store.Reader.
type Store struct {
	client      ReadAPI
	table       string
	eventsTable string
	cursors     *store.CursorCodec
	now         func() time.Time
	log         *slog.Logger

	region     string
	writeClock clock.TimeProvider
	writerMu   sync.Mutex
	writer     RudolphClient
}

var _ store.Reader = (*Store)(nil)

// New returns a reader over o.Table.
func New(o Options) (*Store, error) {
	switch {
	case o.Client == nil:
		return nil, errors.New("dynamo: no client")
	case o.Table == "":
		return nil, errors.New("dynamo: no table name")
	case o.Cursors == nil:
		return nil, errors.New("dynamo: no cursor codec")
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	region := o.Region
	if c, ok := o.Client.(interface{ Options() dynamodb.Options }); ok && region == "" {
		region = c.Options().Region
	}
	return &Store{
		client: o.Client, table: o.Table, eventsTable: o.EventsTable, cursors: o.Cursors, now: now, log: log,
		region: region, writeClock: clock.ConcreteTimeProvider{}, writer: o.RudolphClient,
	}, nil
}

// machineDetailLimit bounds the machine detail Query. Config, Current,
// Groups, ReportedGroups and SyncState are the only rows Rudolph writes in the
// SK range below, so this leaves room for a few more, and rows Rudolph may add
// inside the range later cannot make the read unbounded.
const machineDetailLimit = 8

// GetMachine implements store.MachineReader with one Query on the
// Machine#<id> partition.
func (s *Store) GetMachine(ctx context.Context, machineID string) (store.MachineDetail, error) {
	// Only a canonical UUID names a Mac (the decoders refuse any other ID),
	// so anything else from an address or a form is not found without a
	// read: DynamoDB refuses a partition key over 2048 bytes outright.
	if checkMachineID(machineID) != nil {
		return store.MachineDetail{}, store.ErrNotFound
	}
	// The SK range runs from Config to SyncState so that rows sorting outside
	// it, however many, never push the rows the page needs past the Limit.
	out, err := s.client.Query(ctx, &dynamodb.QueryInput{
		TableName:              aws.String(s.table),
		KeyConditionExpression: aws.String("PK = :pk AND SK BETWEEN :first AND :last"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":    &types.AttributeValueMemberS{Value: "Machine#" + machineID},
			":first": &types.AttributeValueMemberS{Value: skConfig},
			":last":  &types.AttributeValueMemberS{Value: skSyncState},
		},
		Limit:          aws.Int32(machineDetailLimit),
		ConsistentRead: consistentRead(ctx),
	})
	if err != nil {
		return store.MachineDetail{}, fmt.Errorf("dynamo: reading machine: %w", err)
	}
	return DecodeMachinePartition(out.Items)
}

// ListMachineRules implements store.MachineReader.
func (s *Store) ListMachineRules(ctx context.Context, machineID string, p store.PageRequest) (store.Page[store.Rule], error) {
	if err := checkLimit(p); err != nil {
		return store.Page[store.Rule]{}, err
	}
	return s.queryRules(ctx, ruleQuery{
		method:    "ListMachineRules",
		partition: "MachineRules#" + machineID,
		machineID: machineID,
	}, p)
}

// GlobalClientMode implements store.MachineReader with one GetItem of the
// global config. GetMachine does not read it, so it stays one Query.
func (s *Store) GlobalClientMode(ctx context.Context) (store.ClientMode, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: pkGlobalConfig},
			"SK": &types.AttributeValueMemberS{Value: skConfig},
		},
		ConsistentRead: consistentRead(ctx),
	})
	if err != nil {
		return "", fmt.Errorf("dynamo: reading the global config: %w", err)
	}
	return DecodeGlobalClientMode(out.Item)
}

// GlobalConfig implements store.MachineReader with one GetItem of the global
// config.
func (s *Store) GlobalConfig(ctx context.Context) (store.Config, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: pkGlobalConfig},
			"SK": &types.AttributeValueMemberS{Value: skConfig},
		},
		ConsistentRead: consistentRead(ctx),
	})
	if err != nil {
		return store.Config{}, fmt.Errorf("dynamo: reading the global config: %w", err)
	}
	return DecodeConfig(out.Item), nil
}

// ListGroups implements store.GroupReader with one GetItem of the registry.
func (s *Store) ListGroups(ctx context.Context) ([]store.Group, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: consistentRead(ctx),
		Key: map[string]types.AttributeValue{
			"PK": &types.AttributeValueMemberS{Value: "GroupRegistry"},
			"SK": &types.AttributeValueMemberS{Value: "Current"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("dynamo: reading the group registry: %w", err)
	}
	return DecodeGroupRegistry(out.Item), nil
}

// ListGroupRules implements store.GroupReader.
func (s *Store) ListGroupRules(ctx context.Context, group string, p store.PageRequest) (store.Page[store.Rule], error) {
	if err := checkLimit(p); err != nil {
		return store.Page[store.Rule]{}, err
	}
	return s.queryRules(ctx, ruleQuery{
		method:    "ListGroupRules",
		partition: "GroupRules#" + group,
		group:     group,
	}, p)
}

// pkGlobalRules is the partition of the global rules.
const pkGlobalRules = "GlobalRules"

// ruleTypePrefixes are the SK prefixes Rudolph gives each rule type.
// Certificates are "Cert#", not "Certificate#".
var ruleTypePrefixes = map[store.RuleType]string{
	store.RuleTypeBinary:      "Binary#",
	store.RuleTypeCertificate: "Cert#",
	store.RuleTypeTeamID:      "TeamID#",
	store.RuleTypeSigningID:   "SigningID#",
	store.RuleTypeCDHash:      "CDHash#",
}

// ListGlobalRules implements store.RuleReader.
func (s *Store) ListGlobalRules(ctx context.Context, f store.RuleFilter, p store.PageRequest) (store.Page[store.Rule], error) {
	if err := checkLimit(p); err != nil {
		return store.Page[store.Rule]{}, err
	}
	prefix := ""
	if f.RuleType != "" {
		var ok bool
		if prefix, ok = ruleTypePrefixes[f.RuleType]; !ok {
			return store.Page[store.Rule]{}, fmt.Errorf("%w: unknown rule type %q", store.ErrInvalidArgument, f.RuleType)
		}
	}
	q := ruleQuery{
		method:    "ListGlobalRules",
		partition: pkGlobalRules,
		ruleType:  f.RuleType,
		skPrefix:  prefix,
	}
	if f.Policy != "" {
		n, ok := policyNumbers[f.Policy]
		if !ok {
			return store.Page[store.Rule]{}, fmt.Errorf("%w: unknown policy %q", store.ErrInvalidArgument, f.Policy)
		}
		// A FilterExpression would apply after Limit and return short pages,
		// so a policy reads Rudolph's GlobalRulePolicy_SK index instead.
		q.index = indexGlobalRulePolicy
		q.policy = f.Policy
		q.policyNum = strconv.FormatInt(n, 10)
	}
	return s.queryRules(ctx, q, p)
}

// FindRules implements store.RuleReader with one GetItem per rule type the
// identifier can be of: a search by identifier knows the whole key, so it
// needs no Query, and costs the same however many rules there are.
func (s *Store) FindRules(ctx context.Context, target store.RuleTarget, ruleType store.RuleType, identifier string) ([]store.Rule, error) {
	target, finds, err := rudolphrules.CheckFind(target, ruleType, identifier)
	if err != nil {
		return nil, err
	}
	partition := pkGlobalRules
	if target.Kind == store.TargetMachine {
		partition = "MachineRules#" + target.MachineID
	}
	now := s.now()
	var found []store.Rule
	for _, f := range finds {
		out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
			TableName: aws.String(s.table),
			Key: map[string]types.AttributeValue{
				"PK": &types.AttributeValueMemberS{Value: partition},
				"SK": &types.AttributeValueMemberS{Value: f.SortKey},
			},
			ConsistentRead: consistentRead(ctx),
		})
		if err != nil {
			return nil, fmt.Errorf("dynamo: reading %s: %w", partition, err)
		}
		if len(out.Item) == 0 {
			continue
		}
		r, err := decodeStoredRule(out.Item, now)
		if err != nil {
			return nil, err
		}
		found = append(found, r)
	}
	return found, nil
}

// exportPageLimit is the most rules one Query of an export asks for. A page
// also ends at DynamoDB's 1 MB, which a thousand ordinary rules stay under.
const exportPageLimit = 1000

// ExportGlobalRules implements store.RuleReader. Every Query asks for no
// more rules than are still needed to know whether there are more than max,
// so a table far over the cap costs one rule more than the cap, not the
// whole partition.
func (s *Store) ExportGlobalRules(ctx context.Context, max int) ([]store.Rule, error) {
	if max < 1 {
		return nil, store.Invalid("export of at most %d rules", max)
	}
	now := s.now()
	var (
		rules []store.Rule
		size  int
		start map[string]types.AttributeValue
	)
	for {
		out, err := s.client.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			KeyConditionExpression: aws.String("PK = :pk"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": &types.AttributeValueMemberS{Value: pkGlobalRules},
			},
			Limit:             aws.Int32(int32(min(exportPageLimit, max+1-len(rules)))),
			ScanIndexForward:  aws.Bool(true),
			ExclusiveStartKey: start,
		})
		if err != nil {
			return nil, fmt.Errorf("dynamo: exporting %s: %w", pkGlobalRules, err)
		}
		for _, it := range out.Items {
			if len(rules) == max {
				return nil, store.ErrTooManyRules
			}
			r, err := decodeStoredRule(it, now)
			if err != nil {
				return nil, err
			}
			// The list pages show such a rule as UNKNOWN(n); the file has no
			// way to write it that an import would read.
			if !slices.Contains(store.RuleTypes, r.RuleType) || !slices.Contains(store.Policies, r.Policy) {
				return nil, fmt.Errorf("dynamo: exporting rule %q: type %s and policy %s cannot be written to a rules file", r.Identifier, r.RuleType, r.Policy)
			}
			if size += store.ExportSize(r); size > store.MaxExportBytes {
				return nil, store.ErrTooManyRules
			}
			rules = append(rules, r)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return rules, nil
		}
		start = out.LastEvaluatedKey
	}
}

// Rudolph sets GlobalRulePolicy, a copy of Policy, on global rule rows only,
// and indexes it with SK as the range key.
const (
	indexGlobalRulePolicy = "GlobalRulePolicy_SK"
	attrGlobalRulePolicy  = "GlobalRulePolicy"
)

// policyNumbers is the inverse of policies, Rudolph's numbering.
var policyNumbers = func() map[store.Policy]int64 {
	m := make(map[store.Policy]int64, len(policies))
	for n, pol := range policies {
		m[pol] = n
	}
	return m
}()

// Rudolph's machine list indexes. Both are keyed DataType = "SensorData" and
// project the attributes the list shows, so a page is one Query with no
// follow-up reads. A Mac is in an index only if it reported that attribute.
const (
	dataTypeSensorData = "SensorData"
	indexSerialKey     = "DataType_SerialKey"
	indexHostnameKey   = "DataType_HostnameKey"
	attrSerialKey      = "SerialKey"
	attrHostnameKey    = "HostnameKey"
	listMachinesMethod = "ListMachines"
)

// ListMachines implements store.MachineReader with one Query on
// DataType_SerialKey (no filter, or a serial prefix) or DataType_HostnameKey
// (a hostname prefix). Never a FilterExpression: Limit applies before the
// filter, so pages would come back short.
func (s *Store) ListMachines(ctx context.Context, f store.MachineFilter, p store.PageRequest) (store.Page[store.Machine], error) {
	if err := checkLimit(p); err != nil {
		return store.Page[store.Machine]{}, err
	}
	// Rudolph keeps SerialNum as reported (some VMs report mixed case) and
	// indexes SerialKey, the trimmed upper-case serial, and HostnameKey, the
	// trimmed lower-case hostname.
	serial := strings.ToUpper(strings.TrimSpace(f.SerialPrefix))
	hostname := strings.ToLower(strings.TrimSpace(f.HostnamePrefix))
	if serial != "" && hostname != "" {
		return store.Page[store.Machine]{}, fmt.Errorf("%w: filter by serial or hostname, not both", store.ErrInvalidArgument)
	}
	q := machineQuery{index: indexSerialKey, rangeKey: attrSerialKey, prefix: serial}
	if hostname != "" {
		q = machineQuery{index: indexHostnameKey, rangeKey: attrHostnameKey, prefix: hostname}
	}

	in := &dynamodb.QueryInput{
		TableName:              aws.String(s.table),
		IndexName:              aws.String(q.index),
		KeyConditionExpression: aws.String("DataType = :dt"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":dt": &types.AttributeValueMemberS{Value: dataTypeSensorData},
		},
		Limit:            aws.Int32(int32(p.Limit)),
		ScanIndexForward: aws.Bool(true),
	}
	if q.prefix != "" {
		in.KeyConditionExpression = aws.String("DataType = :dt AND begins_with(#rk, :prefix)")
		in.ExpressionAttributeNames = map[string]string{"#rk": q.rangeKey}
		in.ExpressionAttributeValues[":prefix"] = &types.AttributeValueMemberS{Value: q.prefix}
	}
	if p.Cursor != "" {
		start, err := s.decodeMachineCursor(q, p.Cursor)
		if err != nil {
			return store.Page[store.Machine]{}, err
		}
		in.ExclusiveStartKey = start
	}
	out, err := s.client.Query(ctx, in)
	if err != nil {
		return store.Page[store.Machine]{}, fmt.Errorf("dynamo: reading %s: %w", q.index, err)
	}
	page := store.Page[store.Machine]{Items: make([]store.Machine, 0, len(out.Items))}
	for _, it := range out.Items {
		m, err := DecodeMachineListItem(it)
		if errors.Is(err, errMachineID) {
			// Rudolph never writes such a row, so it is skipped like an
			// undecodable event rather than hiding every other Mac.
			s.log.Warn("skipping machine with an invalid machine ID", "pk", keyString(it["PK"]), "err", err)
			continue
		}
		if err != nil {
			return store.Page[store.Machine]{}, err
		}
		page.Items = append(page.Items, m)
	}
	if len(out.LastEvaluatedKey) > 0 {
		if page.NextCursor, err = s.encodeCursor(q.fingerprint(), out.LastEvaluatedKey); err != nil {
			return store.Page[store.Machine]{}, err
		}
	}
	return page, nil
}

// machineQuery is one paginated machine list: an index and an optional,
// already normalised, prefix of its range key.
type machineQuery struct {
	index    string
	rangeKey string
	prefix   string
}

// fingerprint binds a cursor to the index and the normalised prefix, so the
// same prefix typed in another case or with spaces keeps the cursor valid.
func (q machineQuery) fingerprint() string {
	b, _ := json.Marshal([]string{listMachinesMethod, q.index, q.prefix})
	return string(b)
}

// decodeMachineCursor checks that the position is a key of q's index within
// q's prefix, on top of the codec's HMAC.
func (s *Store) decodeMachineCursor(q machineQuery, cursor string) (map[string]types.AttributeValue, error) {
	plain, err := s.decodePosition(q.fingerprint(), cursor)
	if err != nil {
		return nil, err
	}
	if len(plain) != 4 {
		return nil, store.ErrInvalidCursor
	}
	pk, hasPK := plain["PK"]
	sk, hasSK := plain["SK"]
	dt, hasDT := plain["DataType"]
	rk, hasRK := plain[q.rangeKey]
	if !hasPK || !hasSK || !hasDT || !hasRK || !strings.HasPrefix(pk, "Machine#") ||
		sk != skCurrent || dt != dataTypeSensorData || !strings.HasPrefix(rk, q.prefix) {
		return nil, store.ErrInvalidCursor
	}
	key := make(map[string]types.AttributeValue, len(plain))
	for name, v := range plain {
		key[name] = &types.AttributeValueMemberS{Value: v}
	}
	return key, nil
}

func checkLimit(p store.PageRequest) error {
	if p.Limit < 1 || p.Limit > store.MaxPageSize {
		return fmt.Errorf("%w: limit %d outside 1..%d", store.ErrInvalidArgument, p.Limit, store.MaxPageSize)
	}
	return nil
}

// ruleQuery is one paginated rule list: a partition, optionally narrowed to
// one rule type's SK prefix, or, with a policy, the global rules of that
// policy from the GlobalRulePolicy_SK index.
type ruleQuery struct {
	method    string
	partition string
	machineID string
	group     string
	ruleType  store.RuleType
	skPrefix  string
	index     string
	policy    store.Policy
	policyNum string
}

// fingerprint binds a cursor to the method, machine or group, index and filter, but
// not to the page size, so a reader may change the page size and keep going.
func (q ruleQuery) fingerprint() string {
	b, _ := json.Marshal([]string{q.method, q.machineID, q.group, string(q.ruleType), q.index, string(q.policy)})
	return string(b)
}

func (s *Store) queryRules(ctx context.Context, q ruleQuery, p store.PageRequest) (store.Page[store.Rule], error) {
	in := &dynamodb.QueryInput{
		TableName:              aws.String(s.table),
		KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": &types.AttributeValueMemberS{Value: q.partition},
		},
		Limit:            aws.Int32(int32(p.Limit)),
		ScanIndexForward: aws.Bool(true),
	}
	if q.index != "" {
		in.IndexName = aws.String(q.index)
		in.KeyConditionExpression = aws.String("GlobalRulePolicy = :policy")
		in.ExpressionAttributeValues = map[string]types.AttributeValue{
			":policy": &types.AttributeValueMemberN{Value: q.policyNum},
		}
	}
	if q.skPrefix != "" {
		in.KeyConditionExpression = aws.String(*in.KeyConditionExpression + " AND begins_with(SK, :prefix)")
		in.ExpressionAttributeValues[":prefix"] = &types.AttributeValueMemberS{Value: q.skPrefix}
	}
	if p.Cursor != "" {
		start, err := s.decodeCursor(q, p.Cursor)
		if err != nil {
			return store.Page[store.Rule]{}, err
		}
		in.ExclusiveStartKey = start
	}
	out, err := s.client.Query(ctx, in)
	if err != nil {
		return store.Page[store.Rule]{}, fmt.Errorf("dynamo: reading %s: %w", q.partition, err)
	}
	now := s.now()
	page := store.Page[store.Rule]{Items: make([]store.Rule, 0, len(out.Items))}
	for _, it := range out.Items {
		r, err := decodeStoredRule(it, now)
		if err != nil {
			return store.Page[store.Rule]{}, err
		}
		page.Items = append(page.Items, r)
	}
	if len(out.LastEvaluatedKey) > 0 {
		if page.NextCursor, err = s.encodeCursor(q.fingerprint(), out.LastEvaluatedKey); err != nil {
			return store.Page[store.Rule]{}, err
		}
	}
	return page, nil
}

// encodeCursor serialises a LastEvaluatedKey's string and number attributes
// (numbers as their decimal text; decoders know which attributes are numbers)
// as each name and value in name order, every one behind its length. The
// form is canonical, and it adds a few bytes to the key whatever the key
// holds: an event's sort key carries the file_sha256 a Mac uploaded, and JSON
// would write each control character or angle bracket of it as six bytes.
func (s *Store) encodeCursor(fingerprint string, key map[string]types.AttributeValue) (string, error) {
	names := make([]string, 0, len(key))
	for name := range key {
		names = append(names, name)
	}
	slices.Sort(names)
	var position []byte
	for _, name := range names {
		var value string
		switch v := key[name].(type) {
		case *types.AttributeValueMemberS:
			value = v.Value
		case *types.AttributeValueMemberN:
			value = v.Value
		default:
			return "", fmt.Errorf("dynamo: key attribute %s is %T, want a string or number", name, v)
		}
		position = binary.AppendUvarint(position, uint64(len(name)))
		position = append(position, name...)
		position = binary.AppendUvarint(position, uint64(len(value)))
		position = append(position, value...)
	}
	return s.cursors.Encode(fingerprint, string(position))
}

// decodePosition verifies a cursor issued for fingerprint and returns the key
// attributes it carries. Callers still check the names and values against
// their own query.
func (s *Store) decodePosition(fingerprint, cursor string) (map[string]string, error) {
	position, err := s.cursors.Decode(fingerprint, cursor)
	if err != nil {
		return nil, err
	}
	// The signature already vouches for the bytes; a position that does not
	// parse is one signed for another kind of list (the audit trail's), not
	// something to index out of range on.
	rest := []byte(position)
	next := func() (string, bool) {
		n, size := binary.Uvarint(rest)
		if size <= 0 || n > uint64(len(rest)-size) {
			return "", false
		}
		v := string(rest[size : size+int(n)])
		rest = rest[size+int(n):]
		return v, true
	}
	plain := map[string]string{}
	for len(rest) > 0 {
		name, ok1 := next()
		value, ok2 := next()
		if _, twice := plain[name]; !ok1 || !ok2 || twice {
			return nil, store.ErrInvalidCursor
		}
		plain[name] = value
	}
	return plain, nil
}

// decodeCursor checks the key itself as well as the codec's HMAC, so that a
// cursor can never start a Query in a partition or SK range other than its
// own, even if the fingerprint ever stopped covering them.
func (s *Store) decodeCursor(q ruleQuery, cursor string) (map[string]types.AttributeValue, error) {
	plain, err := s.decodePosition(q.fingerprint(), cursor)
	if err != nil {
		return nil, err
	}
	want := 2
	if q.index != "" {
		want = 3
	}
	if len(plain) != want {
		return nil, store.ErrInvalidCursor
	}
	pk, hasPK := plain["PK"]
	sk, hasSK := plain["SK"]
	if !hasPK || !hasSK || pk != q.partition || !strings.HasPrefix(sk, q.skPrefix) {
		return nil, store.ErrInvalidCursor
	}
	key := map[string]types.AttributeValue{
		"PK": &types.AttributeValueMemberS{Value: pk},
		"SK": &types.AttributeValueMemberS{Value: sk},
	}
	if q.index != "" {
		if plain[attrGlobalRulePolicy] != q.policyNum {
			return nil, store.ErrInvalidCursor
		}
		key[attrGlobalRulePolicy] = &types.AttributeValueMemberN{Value: q.policyNum}
	}
	return key, nil
}

// consistentRead is the ConsistentRead of a read the context asks to be
// strongly consistent (store.Consistent), and left out otherwise, so every
// other read stays the cheaper eventually consistent one.
func consistentRead(ctx context.Context) *bool {
	if store.IsConsistent(ctx) {
		return aws.Bool(true)
	}
	return nil
}
