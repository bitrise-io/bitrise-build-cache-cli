//go:build unit

package xcactivitylog_test

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const anonUser = "xcodeuser.anon"

func foreignHomeDirs(body []byte) []string {
	var found []string

	for _, enc := range []func(string) string{
		func(s string) string { return s },
		func(s string) string { return strings.ToUpper(hex.EncodeToString([]byte(s))) },
		func(s string) string { return hex.EncodeToString([]byte(s)) },
	} {
		prefix, want := []byte(enc("/Users/")), []byte(enc(anonUser))

		for rest := body; ; {
			idx := bytes.Index(rest, prefix)
			if idx < 0 {
				break
			}

			rest = rest[idx+len(prefix):]
			if !bytes.HasPrefix(rest, want) {
				found = append(found, string(rest[:min(len(rest), len(want))]))
			}
		}
	}

	return found
}

func TestFixtures_NoForeignHomeDir(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	require.NoError(t, err)

	for _, e := range entries {
		t.Run(e.Name(), func(t *testing.T) {
			var body []byte
			if filepath.Ext(e.Name()) == ".xcactivitylog" {
				body = readFixture(t, e.Name())
			} else {
				raw, readErr := os.ReadFile(filepath.Join("testdata", e.Name()))
				require.NoError(t, readErr)
				body = raw
			}

			assert.Empty(t, foreignHomeDirs(body))
		})
	}
}

func TestForeignHomeDirs(t *testing.T) {
	hexU := func(s string) string { return strings.ToUpper(hex.EncodeToString([]byte(s))) }

	cases := []struct {
		name string
		body string
		want int
	}{
		{name: "anonymised plain", body: "/Users/" + anonUser + "/x", want: 0},
		{name: "anonymised hex", body: hexU("/Users/"+anonUser+"/x") + hex.EncodeToString([]byte("/Users/"+anonUser)), want: 0},
		{name: "plain leak", body: "/Users/someone/x", want: 1},
		{name: "upper hex leak", body: "ab" + hexU("/Users/someone.else/x"), want: 1},
		{name: "lower hex leak", body: hex.EncodeToString([]byte("/Users/someone.else/x")), want: 1},
		{name: "leak at end of body", body: "/Users/", want: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, foreignHomeDirs([]byte(tc.body)), tc.want)
		})
	}
}
