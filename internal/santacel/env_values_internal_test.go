package santacel

// The hand-built santa.cel.v1 descriptor follows northpolesec/protos 8ec6454 (Santa 2026.11): ExecutionContext gains
// `map<string, google.protobuf.ListValue> env_values = 10` and reserves 6, 7 and 9 (was 6 and 7), and the file
// imports google/protobuf/struct.proto. Every other field keeps its number. Santa declares env_values to CEL as
// map(string, list(string)) (Source/common/cel/ActivationImpl.h, Activation<F>::GetVariables), and so must env.

import (
	"slices"
	"testing"

	"cel.dev/cel-go/cel"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestEnvValues_Descriptor(t *testing.T) {
	fields := executionContext.Fields()
	for name, number := range map[string]protoreflect.FieldNumber{
		"target": 1, "args": 2, "envs": 3, "euid": 4, "cwd": 5, "path": 8, "env_values": 10,
	} {
		f := fields.ByName(protoreflect.Name(name))
		if f == nil {
			t.Errorf("ExecutionContext has no field %s", name)
			continue
		}
		if f.Number() != number {
			t.Errorf("ExecutionContext.%s is field %d, want %d", name, f.Number(), number)
		}
	}
	if fields.Len() != 7 {
		t.Errorf("ExecutionContext has %d fields, want 7", fields.Len())
	}
	if f := fields.ByName("env_values"); f != nil {
		if !f.IsMap() || f.MapKey().Kind() != protoreflect.StringKind || f.MapValue().Message() == nil ||
			f.MapValue().Message().FullName() != "google.protobuf.ListValue" {
			t.Errorf("env_values is %v; want map<string, google.protobuf.ListValue>", f)
		}
		if f.JSONName() != "envValues" {
			t.Errorf("env_values JSON name %q, want envValues", f.JSONName())
		}
	}

	reserved := executionContext.ReservedRanges()
	for _, n := range []protoreflect.FieldNumber{6, 7, 9} {
		if !reserved.Has(n) {
			t.Errorf("ExecutionContext does not reserve %d", n)
		}
	}
	for _, n := range []protoreflect.FieldNumber{8, 10} {
		if reserved.Has(n) {
			t.Errorf("ExecutionContext reserves %d, a field", n)
		}
	}

	file := executionContext.ParentFile()
	var imports []string
	for i := range file.Imports().Len() {
		imports = append(imports, file.Imports().Get(i).Path())
	}
	for _, want := range []string{"google/protobuf/struct.proto", "google/protobuf/timestamp.proto"} {
		if !slices.Contains(imports, want) {
			t.Errorf("santa/cel/v1.proto imports %q, want %s too", imports, want)
		}
	}

	// ExecutableFile is unchanged.
	tf := executableFile.Fields()
	for name, number := range map[string]protoreflect.FieldNumber{
		"signing_time": 1, "secure_signing_time": 2, "signing_id": 3, "is_platform_binary": 5, "team_id": 6,
	} {
		if f := tf.ByName(protoreflect.Name(name)); f == nil || f.Number() != number {
			t.Errorf("ExecutableFile.%s is %v, want field %d", name, f, number)
		}
	}
	if tf.Len() != 5 || !executableFile.ReservedRanges().Has(4) {
		t.Errorf("ExecutableFile has %d fields (want 5) or no longer reserves 4", tf.Len())
	}
}

func TestEnvValues_DeclaredAsSantaDeclaresIt(t *testing.T) {
	checked, iss := env.Compile("env_values")
	if iss.Err() != nil {
		t.Fatalf("env_values: %v", iss.Err())
	}
	want := cel.MapType(cel.StringType, cel.ListType(cel.StringType))
	if got := checked.OutputType(); !got.IsExactType(want) {
		t.Errorf("env_values is %s, want %s", got, want)
	}
}
