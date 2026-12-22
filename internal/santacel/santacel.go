// Package santacel checks and evaluates CEL expressions as Santa does for
// rules from Rudolph. Rudolph syncs with Santa's sync protocol v1, so Santa
// (2026.8) compiles a CEL rule's expression in its CEL v1 environment
// (Source/common/cel/Evaluator.mm with IsV2 false): the santa.cel.v1
// ExecutionContext fields as top-level variables, the ReturnValue names but
// UNSPECIFIED as ints, and cel-cpp's standard library with its strings
// extension. An expression Santa cannot compile is not applied at all, so the
// web view refuses one before it is written.
//
// The one exception is env_values, which Santa has from 2026.11: an
// expression reading it is accepted, since current Macs compile it, and
// Warnings says what an older Mac does with the rule.
package santacel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/ext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Context is a sample execution to evaluate an expression against. A zero
// SigningTime or SecureSigningTime is unset, so has() on it is false, as for
// a binary Santa found no such time for.
type Context struct {
	SigningID         string
	TeamID            string
	PlatformBinary    bool
	SigningTime       time.Time
	SecureSigningTime time.Time
	Args              []string
	Envs              map[string]string
	// EnvValues is env_values: every value of each environment variable, in
	// order. Santa fills it separately from envs, so neither is derived from
	// the other here.
	EnvValues map[string][]string
	EUID      int
	CWD       string
	Path      string
}

// returnValues are santa.cel.v1.ReturnValue but UNSPECIFIED, which Santa does
// not declare for v1. 5 to 8 are reserved there: they are v2's TouchID,
// Seatbelt and audit policies.
var returnValues = map[string]int64{
	"ALLOWLIST":            1,
	"ALLOWLIST_COMPILER":   2,
	"BLOCKLIST":            3,
	"SILENT_BLOCKLIST":     4,
	"SILENT_GUI_BLOCKLIST": 9,
	"SILENT_TTY_BLOCKLIST": 10,
}

// Policies are the names an expression can return, in Santa's order.
var Policies = func() []string {
	names := slices.Collect(maps.Keys(returnValues))
	slices.SortFunc(names, func(a, b string) int { return int(returnValues[a] - returnValues[b]) })
	return names
}()

// workshopNames are what Workshop's CEL v2 adds to v1. Santa uses v2 only
// for rules from Workshop, so an expression with any of them fails to compile
// on a Mac syncing with Rudolph.
var (
	workshopVariables = map[string]bool{
		"ancestors": true, "fds": true,
		"REQUIRE_TOUCHID": true, "REQUIRE_TOUCHID_ONLY": true, "SEATBELT": true, "AUDIT": true,
	}
	workshopFunctions = map[string]bool{
		"today": true, "now": true, "days": true, "weekdays": true, "policy_for_range": true, "kill_on_expiry": true,
		"require_touchid_with_cooldown_minutes": true, "require_touchid_only_with_cooldown_minutes": true,
	}
	workshopTargetFields = map[string]bool{"entitlements": true}
)

const workshopFDPrefix = "FD_TYPE_"

// celGoOnlyOverloads are in cel-go's strings extension but not in cel-cpp
// 0.15.0's, which Santa 2026.8 builds with.
var celGoOnlyOverloads = map[string]string{"strings_quote": "strings.quote"}

// contextVariables are the execution context's variables besides target:
// reading any of them makes Santa's result specific to one execution, so it
// is not cached.
var contextVariables = map[string]bool{"args": true, "envs": true, "env_values": true, "euid": true, "cwd": true, "path": true}

// envValues is the variable Santa added in 2026.11; see Warnings.
const envValues = "env_values"

// Santa compiles with the generated descriptor pool of its santa.cel.v1
// protos; this is the same file built by hand, so the repo needs no protoc.
// Field numbers and names are those of northpolesec/protos 8ec6454 (Santa 2026.11).
var (
	executionContext protoreflect.MessageDescriptor
	executableFile   protoreflect.MessageDescriptor
	env              *cel.Env
)

func init() {
	file, err := protodesc.NewFile(v1File(), protoregistry.GlobalFiles)
	if err != nil {
		panic(fmt.Sprintf("santacel: building santa.cel.v1: %v", err))
	}
	executionContext = file.Messages().ByName("ExecutionContext")
	executableFile = file.Messages().ByName("ExecutableFile")
	opts := []cel.EnvOption{cel.TypeDescs(file), ext.Strings()}
	// Santa declares each ExecutionContext field as a variable of the field's
	// own type, but env_values as map(string, list(string)) where the proto
	// has map(string, list(dyn)) (Source/common/cel/ActivationImpl.h), so a
	// comparison of a value with a number fails to compile. cel-go refuses a
	// second declaration on top of DeclareContextProto, hence one by one.
	protoTypes, err := cel.NewEnv(cel.TypeDescs(file))
	if err != nil {
		panic(fmt.Sprintf("santacel: reading the santa.cel.v1 types: %v", err))
	}
	fields := executionContext.Fields()
	for i := range fields.Len() {
		name := string(fields.Get(i).Name())
		if name == envValues {
			opts = append(opts, cel.Variable(name, cel.MapType(cel.StringType, cel.ListType(cel.StringType))))
			continue
		}
		ft, ok := protoTypes.CELTypeProvider().FindStructFieldType(string(executionContext.FullName()), name)
		if !ok {
			panic(fmt.Sprintf("santacel: no type for ExecutionContext.%s", name))
		}
		opts = append(opts, cel.Variable(name, ft.Type))
	}
	for _, name := range Policies {
		opts = append(opts, cel.Constant(name, cel.IntType, types.Int(returnValues[name])))
	}
	env, err = cel.NewEnv(opts...)
	if err != nil {
		panic(fmt.Sprintf("santacel: building the CEL environment: %v", err))
	}
}

func v1File() *descriptorpb.FileDescriptorProto {
	field := func(name string, number int32, t descriptorpb.FieldDescriptorProto_Type, typeName string, repeated bool) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:     proto.String(name),
			JsonName: proto.String(jsonName(name)),
			Number:   proto.Int32(number),
			Type:     t.Enum(),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		}
		if typeName != "" {
			f.TypeName = proto.String(typeName)
		}
		if repeated {
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}
		return f
	}
	optional := func(f *descriptorpb.FieldDescriptorProto, oneof int32) *descriptorpb.FieldDescriptorProto {
		f.Proto3Optional = proto.Bool(true)
		f.OneofIndex = proto.Int32(oneof)
		return f
	}
	const (
		str     = descriptorpb.FieldDescriptorProto_TYPE_STRING
		msg     = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
		i32     = descriptorpb.FieldDescriptorProto_TYPE_INT32
		boolean = descriptorpb.FieldDescriptorProto_TYPE_BOOL
	)
	enumValue := func(name string, n int32) *descriptorpb.EnumValueDescriptorProto {
		return &descriptorpb.EnumValueDescriptorProto{Name: proto.String(name), Number: proto.Int32(n)}
	}
	returnValue := &descriptorpb.EnumDescriptorProto{
		Name:          proto.String("ReturnValue"),
		Value:         []*descriptorpb.EnumValueDescriptorProto{enumValue("UNSPECIFIED", 0)},
		ReservedRange: []*descriptorpb.EnumDescriptorProto_EnumReservedRange{{Start: proto.Int32(5), End: proto.Int32(8)}},
		ReservedName:  []string{"REQUIRE_TOUCHID", "REQUIRE_TOUCHID_ONLY", "SEATBELT", "AUDIT"},
	}
	for _, name := range Policies {
		returnValue.Value = append(returnValue.Value, enumValue(name, int32(returnValues[name])))
	}
	return &descriptorpb.FileDescriptorProto{
		Name:       proto.String("santa/cel/v1.proto"),
		Package:    proto.String("santa.cel.v1"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/struct.proto", "google/protobuf/timestamp.proto"},
		EnumType:   []*descriptorpb.EnumDescriptorProto{returnValue},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("ExecutionContext"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("target", 1, msg, ".santa.cel.v1.ExecutableFile", false),
					field("args", 2, str, "", true),
					field("envs", 3, msg, ".santa.cel.v1.ExecutionContext.EnvsEntry", true),
					field("euid", 4, i32, "", false),
					field("cwd", 5, str, "", false),
					field("path", 8, str, "", false),
					field(envValues, 10, msg, ".santa.cel.v1.ExecutionContext.EnvValuesEntry", true),
				},
				NestedType: []*descriptorpb.DescriptorProto{
					{
						Name: proto.String("EnvsEntry"),
						Field: []*descriptorpb.FieldDescriptorProto{
							field("key", 1, str, "", false),
							field("value", 2, str, "", false),
						},
						Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
					},
					{
						Name: proto.String("EnvValuesEntry"),
						Field: []*descriptorpb.FieldDescriptorProto{
							field("key", 1, str, "", false),
							field("value", 2, msg, ".google.protobuf.ListValue", false),
						},
						Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
					},
				},
				ReservedRange: []*descriptorpb.DescriptorProto_ReservedRange{
					{Start: proto.Int32(6), End: proto.Int32(8)},
					{Start: proto.Int32(9), End: proto.Int32(10)},
				},
			},
			{
				Name: proto.String("ExecutableFile"),
				Field: []*descriptorpb.FieldDescriptorProto{
					optional(field("signing_time", 1, msg, ".google.protobuf.Timestamp", false), 0),
					optional(field("secure_signing_time", 2, msg, ".google.protobuf.Timestamp", false), 1),
					field("signing_id", 3, str, "", false),
					field("is_platform_binary", 5, boolean, "", false),
					field("team_id", 6, str, "", false),
				},
				OneofDecl: []*descriptorpb.OneofDescriptorProto{
					{Name: proto.String("_signing_time")},
					{Name: proto.String("_secure_signing_time")},
				},
				ReservedRange: []*descriptorpb.DescriptorProto_ReservedRange{{Start: proto.Int32(4), End: proto.Int32(5)}},
			},
		},
	}
}

func jsonName(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// Check refuses an expression Santa's CEL v1 would not compile, or whose
// result is not a policy Santa can apply.
func Check(expr string) error {
	_, err := compile(expr)
	return err
}

func compile(expr string) (*cel.Ast, error) {
	parsed, err := parse(expr)
	if err != nil {
		return nil, err
	}
	return check(parsed)
}

func parse(expr string) (*cel.Ast, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, errors.New("the expression is empty")
	}
	parsed, iss := env.Parse(expr)
	if iss.Err() != nil {
		return nil, issuesError(iss)
	}
	return parsed, nil
}

func check(parsed *cel.Ast) (*cel.Ast, error) {
	checked, iss := env.Check(parsed)
	if iss.Err() != nil {
		if names := workshopOnly(parsed.NativeRep().Expr()); len(names) > 0 {
			return nil, fmt.Errorf("%s only in Workshop (North Pole Security's commercial sync server): Santa applies rules from Rudolph with CEL v1, which does not have %s",
				describe(names), plural(names, "it", "them"))
		}
		return nil, issuesError(iss)
	}
	native := checked.NativeRep()
	for _, ref := range native.ReferenceMap() {
		for _, id := range ref.OverloadIDs {
			if name, ok := celGoOnlyOverloads[id]; ok {
				return nil, fmt.Errorf("%s is not in the CEL strings extension Santa has", name)
			}
		}
	}
	switch t := checked.OutputType(); {
	case t.IsExactType(cel.BoolType), t.IsExactType(cel.IntType), t.IsExactType(cel.DynType):
	default:
		return nil, fmt.Errorf("the expression gives a %s; it must return true/false or a policy such as ALLOWLIST or BLOCKLIST", t)
	}
	return checked, nil
}

// Position is where in an expression one of cel-go's errors is, both counted
// from 1; Column counts characters.
type Position struct {
	Line   int
	Column int
}

// positionedError is a compile error that knows where its errors are, so a
// page can point at them in the expression as well as naming line and column.
type positionedError struct {
	msg string
	at  []Position
}

func (e *positionedError) Error() string { return e.msg }

// Positions are the places a compile error from Check, Evaluate or Try names,
// in the order its message names them; nil for any other error.
func Positions(err error) []Position {
	var p *positionedError
	if errors.As(err, &p) {
		return p.at
	}
	return nil
}

// issuesError puts cel-go's errors on one line each, with where they are, in
// place of its caret drawing, which needs a monospaced block to make sense.
func issuesError(iss *cel.Issues) error {
	var lines []string
	var at []Position
	for _, e := range iss.Errors() {
		msg := e.Message
		if loc := e.Location; loc != nil && loc.Line() > 0 {
			msg = fmt.Sprintf("%s (line %d, column %d)", msg, loc.Line(), loc.Column()+1)
			at = append(at, Position{Line: loc.Line(), Column: loc.Column() + 1})
		}
		lines = append(lines, msg)
	}
	if len(lines) == 0 {
		return iss.Err()
	}
	return &positionedError{msg: strings.Join(lines, "; "), at: at}
}

func describe(names []string) string {
	list := names[0]
	if n := len(names); n > 1 {
		list = strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return "the expression uses " + list + ", which " + plural(names, "is", "are") + " available"
}

func plural(names []string, one, many string) string {
	if len(names) == 1 {
		return one
	}
	return many
}

// workshopOnly lists the v2 names an expression uses, leaving out
// comprehension variables that happen to share a name.
func workshopOnly(e ast.Expr) []string {
	var found []string
	add := func(name string) {
		if !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	walk(e, nil, func(e ast.Expr, bound []string) {
		switch e.Kind() {
		case ast.IdentKind:
			name := e.AsIdent()
			if !slices.Contains(bound, name) && (workshopVariables[name] || strings.HasPrefix(name, workshopFDPrefix)) {
				add(name)
			}
		case ast.CallKind:
			if call := e.AsCall(); !call.IsMemberFunction() && workshopFunctions[call.FunctionName()] {
				add(call.FunctionName() + "()")
			}
		case ast.SelectKind:
			sel := e.AsSelect()
			op := sel.Operand()
			if op.Kind() == ast.IdentKind && op.AsIdent() == "target" && !slices.Contains(bound, "target") && workshopTargetFields[sel.FieldName()] {
				add("target." + sel.FieldName())
			}
		}
	})
	return found
}

// walk visits every expression with the comprehension variables in scope.
func walk(e ast.Expr, bound []string, visit func(ast.Expr, []string)) {
	if e == nil {
		return
	}
	visit(e, bound)
	switch e.Kind() {
	case ast.CallKind:
		call := e.AsCall()
		if call.IsMemberFunction() {
			walk(call.Target(), bound, visit)
		}
		for _, a := range call.Args() {
			walk(a, bound, visit)
		}
	case ast.ComprehensionKind:
		c := e.AsComprehension()
		walk(c.IterRange(), bound, visit)
		walk(c.AccuInit(), bound, visit)
		inner := append(slices.Clone(bound), c.IterVar(), c.AccuVar())
		if c.HasIterVar2() {
			inner = append(inner, c.IterVar2())
		}
		walk(c.LoopCondition(), inner, visit)
		walk(c.LoopStep(), inner, visit)
		walk(c.Result(), append(slices.Clone(bound), c.AccuVar()), visit)
	case ast.ListKind:
		for _, el := range e.AsList().Elements() {
			walk(el, bound, visit)
		}
	case ast.MapKind:
		for _, entry := range e.AsMap().Entries() {
			walk(entry.AsMapEntry().Key(), bound, visit)
			walk(entry.AsMapEntry().Value(), bound, visit)
		}
	case ast.SelectKind:
		walk(e.AsSelect().Operand(), bound, visit)
	case ast.StructKind:
		for _, f := range e.AsStruct().Fields() {
			walk(f.AsStructField().Value(), bound, visit)
		}
	}
}

// Cacheable reports whether Santa may cache the expression's result for the
// binary: only when it reads nothing but target, since args, envs,
// env_values, euid, cwd and path differ from one execution to the next. Santa decides on what an
// evaluation actually read, so an expression that reads them only on some
// branches is cached when it did not; this answers for every execution.
func Cacheable(expr string) (bool, error) {
	checked, err := compile(expr)
	if err != nil {
		return false, err
	}
	return cacheable(checked), nil
}

func cacheable(checked *cel.Ast) bool {
	cacheable := true
	walk(checked.NativeRep().Expr(), nil, func(e ast.Expr, bound []string) {
		if e.Kind() == ast.IdentKind && contextVariables[e.AsIdent()] && !slices.Contains(bound, e.AsIdent()) {
			cacheable = false
		}
	})
	return cacheable
}

// envValuesWarning is what an admin needs to know before relying on a rule
// that reads env_values. Santa compiles a CEL rule when a sync delivers it and
// skips one it cannot compile, storing the sync's other rules (2026.8 and
// 2026.11, Source/santad/DataLayer/SNTRuleTable.mm, addExecutionRules).
// Rudolph sends a Mac its own and its groups' rules on every sync, but a
// global rule only from the rules feed, when the rule is written, or in a
// clean sync, which it also forces 7 to 17 days after the Mac's last one
// (internal/handlers/ruledownload/machine_sync.go and feed_sync.go,
// internal/handlers/preflight/clean_sync.go): upgrading Santa does not by
// itself bring a skipped global rule back.
const envValuesWarning = "env_values needs Santa 2026.11: an older Mac skips this rule when it syncs and keeps any earlier version of it. " +
	"After that Mac is upgraded, a rule for one Mac or a group arrives at its next sync, but a global rule only when the rule next changes or at the Mac's next clean sync " +
	"(every 7 to 17 days, or sooner with 'Request a clean sync' on the Mac's page)."

// Warnings lists what to tell the person about an expression Check accepts
// that does not stop it being saved: today only that it reads env_values. It
// is nil for any other expression, and for one that does not parse. A
// comprehension variable or a string that shares the name reads nothing.
func Warnings(expr string) []string {
	// Rule pages ask for every CEL rule they list, and nearly none uses the
	// name: parsing is kept for those that might.
	if !strings.Contains(expr, envValues) {
		return nil
	}
	parsed, err := parse(expr)
	if err != nil {
		return nil
	}
	reads := false
	walk(parsed.NativeRep().Expr(), nil, func(e ast.Expr, bound []string) {
		if e.Kind() == ast.IdentKind && e.AsIdent() == envValues && !slices.Contains(bound, envValues) {
			reads = true
		}
	})
	if !reads {
		return nil
	}
	return []string{envValuesWarning}
}

// costLimit bounds an evaluation from the try form, which anyone signed in
// can use; Santa's own rules are nowhere near it.
const costLimit = 1_000_000

// tryDeadline stops a try that takes too long however little it builds, as
// calls cel-go charges as one can each take far longer than that suggests.
// Real expressions evaluate in well under a millisecond.
const tryDeadline = time.Second

// interruptEvery is how many iterations of a loop cel-go runs between looks
// at the deadline.
const interruptEvery = 100

var errTryDeadline = fmt.Errorf("the expression took longer than the %d second the try form allows", int(tryDeadline/time.Second))

// Evaluate runs an expression against a sample execution and returns the
// policy Santa would apply: true is ALLOWLIST, false BLOCKLIST, and an int
// the policy with that number. UNSPECIFIED, the values reserved for v2 and
// runtime errors are errors, as Santa then applies no rule.
//
// It is the try form's, open to anyone signed in, so it refuses an expression
// that builds or compiles more than the bounds in try.go allow, as it does so,
// or that takes longer than tryDeadline.
func Evaluate(expr string, c Context) (string, error) {
	result, _, err := Try(expr, c)
	return result, err
}

// Try is Evaluate that also reports whether Santa may cache the result, as
// Cacheable does, from the expression it has checked already: parsing and
// checking are most of what a long expression costs, so the try form does
// them once.
func Try(expr string, c Context) (result string, cacheableResult bool, err error) {
	result, cacheableResult, _, err = TryCompiled(expr, c)
	return result, cacheableResult, err
}

// TryCompiled is Try that also reports, when it fails, whether the expression
// had passed the check Check makes: the failure is then one of running it on
// this sample (or of the try form's own bounds), not a reason Santa would
// skip the rule, and the try form says so.
func TryCompiled(expr string, c Context) (result string, cacheableResult, compiled bool, err error) {
	if negativeNumbers(expr) > maxTryNegativeNumbers {
		return "", false, false, errTryNegativeCount
	}
	parsed, err := parse(expr)
	if err != nil {
		return "", false, false, err
	}
	if err := checkParsed(parsed.NativeRep().Expr()); err != nil {
		return "", false, false, err
	}
	checked, err := check(parsed)
	if err != nil {
		return "", false, false, err
	}
	var guard tryGuard
	prg, err := env.Program(checked, cel.CostLimit(costLimit), cel.InterruptCheckFrequency(interruptEvery), guard.programOption())
	if err != nil {
		return "", false, true, err
	}
	vars, err := cel.ContextProtoVars(c.message())
	if err != nil {
		return "", false, true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), tryDeadline)
	defer cancel()
	out, _, err := prg.ContextEval(ctx, vars)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, true, errTryDeadline
		}
		return "", false, true, err
	}
	result, err = policy(out)
	if err != nil {
		return "", false, true, err
	}
	return result, cacheable(checked), true, nil
}

func policy(out ref.Val) (string, error) {
	switch v := out.(type) {
	case types.Bool:
		if v {
			return "ALLOWLIST", nil
		}
		return "BLOCKLIST", nil
	case types.Int:
		for name, n := range returnValues {
			if n == int64(v) {
				return name, nil
			}
		}
		return "", fmt.Errorf("the expression returned %d, which is not a policy Santa applies to rules from Rudolph", int64(v))
	}
	return "", fmt.Errorf("the expression returned %v (%s); it must return true/false or a policy such as ALLOWLIST", out, out.Type())
}

func (c Context) message() proto.Message {
	target := dynamicpb.NewMessage(executableFile)
	fields := executableFile.Fields()
	target.Set(fields.ByName("signing_id"), protoreflect.ValueOfString(c.SigningID))
	target.Set(fields.ByName("team_id"), protoreflect.ValueOfString(c.TeamID))
	target.Set(fields.ByName("is_platform_binary"), protoreflect.ValueOfBool(c.PlatformBinary))
	if !c.SigningTime.IsZero() {
		target.Set(fields.ByName("signing_time"), protoreflect.ValueOfMessage(timestamppb.New(c.SigningTime).ProtoReflect()))
	}
	if !c.SecureSigningTime.IsZero() {
		target.Set(fields.ByName("secure_signing_time"), protoreflect.ValueOfMessage(timestamppb.New(c.SecureSigningTime).ProtoReflect()))
	}

	m := dynamicpb.NewMessage(executionContext)
	fields = executionContext.Fields()
	m.Set(fields.ByName("target"), protoreflect.ValueOfMessage(target))
	args := m.Mutable(fields.ByName("args")).List()
	for _, a := range c.Args {
		args.Append(protoreflect.ValueOfString(a))
	}
	envs := m.Mutable(fields.ByName("envs")).Map()
	for k, v := range c.Envs {
		envs.Set(protoreflect.ValueOfString(k).MapKey(), protoreflect.ValueOfString(v))
	}
	envValuesMap := m.Mutable(fields.ByName(envValues)).Map()
	for k, values := range c.EnvValues {
		list := &structpb.ListValue{}
		for _, v := range values {
			list.Values = append(list.Values, structpb.NewStringValue(v))
		}
		envValuesMap.Set(protoreflect.ValueOfString(k).MapKey(), protoreflect.ValueOfMessage(list.ProtoReflect()))
	}
	m.Set(fields.ByName("euid"), protoreflect.ValueOfInt32(int32(c.EUID)))
	m.Set(fields.ByName("cwd"), protoreflect.ValueOfString(c.CWD))
	m.Set(fields.ByName("path"), protoreflect.ValueOfString(c.Path))
	return m
}
