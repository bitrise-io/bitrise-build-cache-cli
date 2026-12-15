//go:build unit

package analyzerupload

import (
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
	"partial":                    classToken,
	"unjoined":                   classToken,
	"build.title":                classText,
	"build.scheme":               classText,
	"build.command":              classText,
	"build.buildDescriptionHash": classToken,
	"build.planHash":             classToken,
	"build.derivedDataPath":      classKeyOrPath,
	"tasks[].key":                classKeyOrPath,
	"tasks[].target":             classKeyOrPath,
	"tasks[].tool":               classKeyOrPath,
	"tasks[].inputs":             classKeyOrPath,
	"tasks[].outputs":            classKeyOrPath,
	"tasks[].args":               classArgv,
	"tasks[].manifestKey":        classKeyOrPath,
	"tasks[].executionReason":    classToken,
	"tasks[].signature":          classToken,
	"tasks[].changeCauseKeys":    classKeyOrPath,
	"tasks[].valueHash":          classToken,
	"dependencies[].from":        classKeyOrPath,
	"dependencies[].to":          classKeyOrPath,
	"rootCauseKeys":              classKeyOrPath,
	"inputFiles[].path":          classKeyOrPath,
	"inputFiles[].sha256":        classToken,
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

func TestWalkFields_ReportsAnUnsupportedLeaf(t *testing.T) {
	type nested struct {
		Envs map[string]string `json:"envs"`
	}
	type report struct {
		Name  string        `json:"name"`
		Ptr   *string       `json:"ptr"`
		Items []nested      `json:"items"`
		Wait  time.Duration `json:"wait"`
	}

	fields, unsupported := walkFields(reflect.TypeFor[report]())

	assert.ElementsMatch(t, []string{"ptr", "items[].envs"}, unsupported)
	assert.ElementsMatch(t, []string{"name", "wait"}, slices.Collect(maps.Keys(fields)))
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

var timeType = reflect.TypeFor[time.Time]() //nolint:gochecknoglobals

// reportFields maps the JSON path of every exported leaf field of a Report to its type.
func reportFields() map[string]reflect.Type {
	fields, _ := walkFields(reflect.TypeFor[buildanalyzer.Report]())

	return fields
}

// walkFields also returns the leaves whose kind it can't tell holds no string, so none goes unclassified.
func walkFields(typ reflect.Type) (map[string]reflect.Type, []string) {
	fields := map[string]reflect.Type{}
	var unsupported []string
	collectFields(typ, "", fields, &unsupported)

	return fields, unsupported
}

func collectFields(typ reflect.Type, prefix string, out map[string]reflect.Type, unsupported *[]string) {
	for _, f := range reflect.VisibleFields(typ) {
		if !f.IsExported() {
			continue
		}

		path := prefix + jsonName(f)
		switch {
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
	switch typ.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	case reflect.Struct:
		return typ == timeType
	default:
		return false
	}
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")

	return name
}

func isStringish(typ reflect.Type) bool {
	return typ.Kind() == reflect.String || typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.String
}

func oneOfEach() buildanalyzer.Report {
	return buildanalyzer.Report{
		Tasks:        make([]buildanalyzer.Task, 1),
		Dependencies: make([]buildanalyzer.Dependency, 1),
		InputFiles:   make([]buildanalyzer.InputFile, 1),
	}
}

// fieldAt walks path from v, into the first element of each slice on the way.
func fieldAt(v reflect.Value, path string) reflect.Value {
	for seg := range strings.SplitSeq(path, ".") {
		name, isSlice := strings.CutSuffix(seg, "[]")
		fields := reflect.VisibleFields(v.Type())
		i := slices.IndexFunc(fields, func(f reflect.StructField) bool { return f.IsExported() && jsonName(f) == name })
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
