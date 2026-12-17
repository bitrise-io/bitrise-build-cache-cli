//go:build unit

package analyzerupload

import (
	"encoding"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

type fieldClass string

const (
	// argv and text fields are redacted.
	classArgv fieldClass = "argv"
	classText fieldClass = "text"
	// keyOrPath fields are normalized, never masked: other fields reference them byte for byte.
	classKeyOrPath fieldClass = "keyOrPath"
	// token fields are enums, hashes and stage names the analyzer computes.
	classToken fieldClass = "token"
)

// stringFieldClasses must name every string field of the Report, so a new one is classified before it is uploaded.
var stringFieldClasses = map[string]fieldClass{ //nolint:gochecknoglobals
	"partial":                        classToken,
	"unjoined":                       classToken,
	"build.title":                    classText,
	"build.scheme":                   classText,
	"build.command":                  classText,
	"build.buildDescriptionHash":     classToken,
	"build.planHash":                 classToken,
	"build.derivedDataPath":          classKeyOrPath,
	"tasks[].key":                    classKeyOrPath,
	"tasks[].target":                 classKeyOrPath,
	"tasks[].tool":                   classKeyOrPath,
	"tasks[].inputs":                 classKeyOrPath,
	"tasks[].outputs":                classKeyOrPath,
	"tasks[].args":                   classArgv,
	"tasks[].manifestKey":            classKeyOrPath,
	"tasks[].executionReason":        classToken,
	"tasks[].signature":              classToken,
	"tasks[].changeCauseKeys":        classKeyOrPath,
	"tasks[].valueHash":              classToken,
	"tasks[].diagnostics[].severity": classToken,
	"tasks[].diagnostics[].message":  classText,
	"tasks[].diagnostics[].file":     classKeyOrPath,
	"tasks[].output":                 classText,
	"dependencies[].from":            classKeyOrPath,
	"dependencies[].to":              classKeyOrPath,
	"rootCauseKeys":                  classKeyOrPath,
	"inputFiles[].path":              classKeyOrPath,
	"inputFiles[].sha256":            classToken,
}

func TestReportStringFields_AreAllClassified(t *testing.T) {
	var got []string
	for path, typ := range reportFields() {
		if isStringish(typ) {
			got = append(got, path)
		}
	}

	want := slices.Collect(maps.Keys(stringFieldClasses))

	assert.ElementsMatch(t, want, got, "classify the new string field in stringFieldClasses, or drop the removed one")
}

func TestReportFields_HaveOnlyKindsTheWalkClassifies(t *testing.T) {
	_, unsupported := walkFields(reflect.TypeFor[buildanalyzer.Report]())

	assert.Empty(t, unsupported, "extend walkFields to the new field's kind, then classify it")
}

type selfMarshaled struct {
	Name string `json:"name"`
}

func (selfMarshaled) MarshalJSON() ([]byte, error) { return []byte(`{}`), nil }

type ptrTextMarshaled struct {
	Name string `json:"name"`
}

func (*ptrTextMarshaled) MarshalText() ([]byte, error) { return nil, nil }

type selfMarshaledArgs []string

func (selfMarshaledArgs) MarshalJSON() ([]byte, error) { return []byte(`[]`), nil }

func TestWalkFields_ReportsAnUnsupportedLeaf(t *testing.T) {
	type nested struct {
		Envs map[string]string `json:"envs"`
	}
	type Embedded struct {
		Promoted string `json:"promoted"`
	}
	type Tagged struct{}
	type report struct {
		Embedded
		Tagged `json:"tagged"`

		Name     string        `json:"name"`
		Ptr      *string       `json:"ptr"`
		Items    []nested      `json:"items"`
		Wait     time.Duration `json:"wait"`
		Untagged string
		Other    string
		Skipped  string            `json:"-"`
		Custom   selfMarshaled     `json:"custom"`
		Customs  []selfMarshaled   `json:"customs"`
		Text     ptrTextMarshaled  `json:"text"`
		Args     selfMarshaledArgs `json:"args"`
	}

	fields, unsupported := walkFields(reflect.TypeFor[report]())

	assert.ElementsMatch(t, []string{"tagged", "ptr", "items[].envs", "custom", "customs", "text", "args"}, unsupported)
	assert.ElementsMatch(t, []string{"promoted", "name", "wait", "Untagged", "Other"}, slices.Collect(maps.Keys(fields)))

	_, unsupported = walkFields(reflect.TypeFor[selfMarshaled]())
	assert.Equal(t, []string{""}, unsupported)
}

func TestRedactor_HandlesEachStringFieldByItsClass(t *testing.T) {
	const (
		secret = "CANARYSECRETVALUE"
		home   = "/Users/fixture-user"
		canary = secret + " file://" + home + "/x"
	)
	r := NewRedactor(map[string]string{EnvSecretKeyList: "CANARY", "CANARY": secret}, home)

	for path, class := range stringFieldClasses {
		t.Run(path, func(t *testing.T) {
			rep := oneOfEach()
			setField(reflect.ValueOf(&rep).Elem(), path, canary)

			got := fieldString(reflect.ValueOf(r.Redact(rep)), path)

			switch class {
			case classArgv, classText:
				assert.NotContains(t, got, secret)
				assert.NotContains(t, got, home)
			case classKeyOrPath, classToken:
				assert.Equal(t, canary, got)
			}
		})
	}
}

// Private — reflection over the Report's JSON shape

var (
	timeType      = reflect.TypeFor[time.Time]()              //nolint:gochecknoglobals
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()         //nolint:gochecknoglobals
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]() //nolint:gochecknoglobals
)

// reportFields maps the JSON path of every exported leaf field of a Report to its type.
func reportFields() map[string]reflect.Type {
	fields, _ := walkFields(reflect.TypeFor[buildanalyzer.Report]())

	return fields
}

// walkFields also returns the leaves whose kind it can't tell holds no string, so none goes unclassified.
func walkFields(typ reflect.Type) (map[string]reflect.Type, []string) {
	fields := map[string]reflect.Type{}
	if marshalsItself(typ) {
		return fields, []string{""}
	}

	var unsupported []string
	collectFields(typ, "", fields, &unsupported)

	return fields, unsupported
}

func collectFields(typ reflect.Type, prefix string, out map[string]reflect.Type, unsupported *[]string) {
	for _, f := range reflect.VisibleFields(typ) {
		name, ok := jsonName(f)
		if !ok {
			continue
		}

		path := prefix + name
		switch {
		case f.Anonymous && f.Type.Kind() == reflect.Struct, marshalsItself(f.Type):
			*unsupported = append(*unsupported, path)
		case f.Type.Kind() == reflect.Struct && f.Type != timeType:
			collectFields(f.Type, path+".", out, unsupported)
		case f.Type.Kind() == reflect.Slice && f.Type.Elem().Kind() == reflect.Struct && f.Type.Elem() != timeType:
			collectFields(f.Type.Elem(), path+"[].", out, unsupported)
		case isScalar(f.Type) || isStringish(f.Type):
			out[path] = f.Type
		default:
			*unsupported = append(*unsupported, path)
		}
	}
}

func isScalar(typ reflect.Type) bool {
	scalars := []reflect.Kind{
		reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64,
	}

	return typ == timeType || slices.Contains(scalars, typ.Kind())
}

// jsonName is f's key in encoding/json's output; false for a field it leaves out or, as an untagged embedded struct, flattens.
func jsonName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	name, _, _ := strings.Cut(tag, ",")
	switch {
	case tag == "-":
		return "", false
	case f.Anonymous && f.Type.Kind() == reflect.Struct:
		return name, name != ""
	case !f.IsExported():
		return "", false
	case name == "":
		return f.Name, true
	}

	return name, true
}

func hasJSONName(f reflect.StructField, name string) bool {
	got, ok := jsonName(f)

	return ok && got == name
}

func marshalsItself(typ reflect.Type) bool {
	return implementsMarshaler(typ) || typ.Kind() == reflect.Slice && implementsMarshaler(typ.Elem())
}

func implementsMarshaler(typ reflect.Type) bool {
	ptr := reflect.PointerTo(typ)

	return typ != timeType && (ptr.Implements(jsonMarshaler) || ptr.Implements(textMarshaler))
}

func isStringish(typ reflect.Type) bool {
	return typ.Kind() == reflect.String || typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.String
}

func oneOfEach() buildanalyzer.Report {
	return buildanalyzer.Report{
		Tasks:        []buildanalyzer.Task{{Diagnostics: make([]buildanalyzer.Diagnostic, 1)}},
		Dependencies: make([]buildanalyzer.Dependency, 1),
		InputFiles:   make([]buildanalyzer.InputFile, 1),
	}
}

// fieldAt walks path from v, into the first element of each slice on the way.
func fieldAt(v reflect.Value, path string) reflect.Value {
	for seg := range strings.SplitSeq(path, ".") {
		name, isSlice := strings.CutSuffix(seg, "[]")
		fields := reflect.VisibleFields(v.Type())
		i := slices.IndexFunc(fields, func(f reflect.StructField) bool { return hasJSONName(f, name) })
		v = v.FieldByIndex(fields[i].Index)
		if isSlice {
			v = v.Index(0)
		}
	}

	return v
}

func setField(v reflect.Value, path, s string) {
	f := fieldAt(v, path)
	if f.Kind() == reflect.Slice {
		f.Set(reflect.ValueOf([]string{s}))

		return
	}
	f.SetString(s)
}

func fieldString(v reflect.Value, path string) string {
	f := fieldAt(v, path)
	if f.Kind() == reflect.Slice {
		parts := make([]string, f.Len())
		for i := range parts {
			parts[i] = f.Index(i).String()
		}

		return strings.Join(parts, " ")
	}

	return f.String()
}
