//go:build unit

package xcactivitylog_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	alphanumeric  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	usernameChars = alphanumeric + "._-"
)

//nolint:gochecknoglobals // read-only
var (
	allowedUsers    = []string{"xcodeuser.anon", "vagrant", "runner", "Shared"}
	userPrefixes    = []string{"/Users/", `\/Users\/`, `USER\=`, `_OWNER\=`, `VERSION_INFO_BUILDER\=`}
	allowedTeams    = []string{"FAKETEAMID"}
	teamPrefixes    = []string{`DEVELOPMENT_TEAM\=`, `application-identifier" = "`, `team-identifier" = `}
	signingPrefixes = []string{"Development:", "Distribution:", "Developer:", "Application:", "Installer:"}
	tempDirPrefixes = []string{"/var/folders/", `\/var\/folders\/`}
	zeroedTempDir   = "00/000000000000000000000000000000"
	base64JSONRuns  = regexp.MustCompile(`eyJ[A-Za-z0-9+/]+={0,2}`)
	encodings       = []func(string) string{
		func(s string) string { return s },
		func(s string) string { return strings.ToUpper(hex.EncodeToString([]byte(s))) },
		func(s string) string { return hex.EncodeToString([]byte(s)) },
	}
)

// personalData returns what follows each user, temp-dir or team prefix unless it is a whole allowed placeholder,
// and what follows each signing-certificate prefix; prefixes are matched plain and hex-encoded, in the body
// and its decoded eyJ base64 runs.
func personalData(body []byte) []string {
	scanned := append([]byte{}, body...)
	for _, run := range base64JSONRuns.FindAll(body, -1) {
		decoded := make([]byte, base64.StdEncoding.DecodedLen(len(run)))
		n, _ := base64.StdEncoding.Decode(decoded, run)
		scanned = append(append(scanned, '\n'), decoded[:n]...)
	}

	var found []string

	for _, enc := range encodings {
		for _, p := range userPrefixes {
			found = append(found, unallowedAfter(scanned, enc(p), allowedUsers, usernameChars, enc)...)
		}

		for _, p := range tempDirPrefixes {
			zeroed := zeroedTempDir
			if strings.HasPrefix(p, `\`) {
				zeroed = strings.ReplaceAll(zeroedTempDir, "/", `\/`)
			}

			found = append(found, unallowedAfter(scanned, enc(p), []string{zeroed}, alphanumeric, enc)...)
		}

		for _, p := range teamPrefixes {
			found = append(found, unallowedAfter(scanned, enc(p), allowedTeams, alphanumeric, enc)...)
		}

		for _, p := range signingPrefixes {
			found = append(found, unallowedAfter(scanned, enc(p), nil, "", enc)...)
		}
	}

	return found
}

func unallowedAfter(body []byte, prefix string, allowed []string, cont string, enc func(string) string) []string {
	var found []string

	for rest := body; ; {
		idx := bytes.Index(rest, []byte(prefix))
		if idx < 0 {
			return found
		}

		rest = rest[idx+len(prefix):]
		if !slices.ContainsFunc(allowed, func(a string) bool { return isWhole(rest, enc(a), cont, enc) }) {
			found = append(found, prefix+string(rest[:min(len(rest), 32)]))
		}
	}
}

// isWhole reports whether rest starts with value and no cont character extends it.
func isWhole(rest []byte, value, cont string, enc func(string) string) bool {
	if !bytes.HasPrefix(rest, []byte(value)) {
		return false
	}

	tail := rest[len(value):]

	return !strings.ContainsFunc(cont, func(c rune) bool { return bytes.HasPrefix(tail, []byte(enc(string(c)))) })
}

func TestFixtures_NoPersonalData(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	require.NoError(t, err)

	for _, e := range entries {
		t.Run(e.Name(), func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("testdata", e.Name()))
			require.NoError(t, err)

			if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
				gz, gzErr := gzip.NewReader(bytes.NewReader(body))
				require.NoError(t, gzErr)
				body, err = io.ReadAll(gz)
				require.NoError(t, err)
			}

			assert.Empty(t, personalData(body))
		})
	}
}

func TestPersonalData(t *testing.T) {
	hexU := func(s string) string { return strings.ToUpper(hex.EncodeToString([]byte(s))) }
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	cases := []struct {
		name string
		body string
		want int
	}{
		{name: "anonymised plain", body: "/Users/xcodeuser.anon/x", want: 0},
		{name: "anonymised hex", body: hexU("/Users/xcodeuser.anon/x") + hex.EncodeToString([]byte("/Users/xcodeuser.anon")), want: 0},
		{name: "CI homes", body: "/Users/vagrant/x /Users/runner/x /Users/Shared/x", want: 0},
		{name: "plain leak", body: "/Users/someone/x", want: 1},
		{name: "allowed-prefix username collision", body: "/Users/runner-personal/project", want: 1},
		{name: "allowed-prefix setting collision", body: `USER\=runner.personal `, want: 1},
		{name: "hex allowed-prefix collision", body: hexU("/Users/vagrant2/x"), want: 1},
		{name: "upper hex leak", body: "ab" + hexU("/Users/someone.else/x"), want: 1},
		{name: "lower hex leak", body: hex.EncodeToString([]byte("/Users/someone.else/x")), want: 1},
		{name: "leak at end of body", body: "/Users/", want: 1},
		{name: "anonymised JSON-escaped", body: `"\/Users\/xcodeuser.anon\/dev"`, want: 0},
		{name: "JSON-escaped leak", body: `"\/Users\/someone\/dev"`, want: 1},
		{name: "anonymised owner settings", body: `USER\=xcodeuser.anon INSTALL_OWNER\=runner ALTERNATE_OWNER\=vagrant VERSION_INFO_BUILDER\=xcodeuser.anon`, want: 0},
		{name: "USER leak", body: `USER\=someone `, want: 1},
		{name: "INSTALL_OWNER leak", body: `INSTALL_OWNER\=someone `, want: 1},
		{name: "ALTERNATE_OWNER leak", body: `ALTERNATE_OWNER\=someone `, want: 1},
		{name: "VERSION_INFO_BUILDER leak", body: `VERSION_INFO_BUILDER\=someone `, want: 1},
		{name: "anonymised base64 JSON", body: `216"` + b64(`{"path":"\/Users\/xcodeuser.anon\/dev"}`) + `0#`, want: 0},
		{name: "base64 JSON leak", body: `216"` + b64(`{"path":"\/Users\/someone\/dev"}`) + `0#`, want: 1},
		{name: "base64 JSON leak, unpadded run followed by digits", body: `216"` + b64(`{"path":"\/Users\/someone\/dev"}1`) + `12#`, want: 1},
		{name: "zeroed temp dir", body: "/var/folders/" + zeroedTempDir + "/T/x", want: 0},
		{name: "temp dir leak", body: "/var/folders/3d/abcdefghijklmnopqrstuvwxyz0123/T/x", want: 1},
		{name: "hex temp dir leak", body: hexU("/var/folders/3d/abcdefghijklmnopqrstuvwxyz0123/T/x"), want: 1},
		{name: "zeroed JSON-escaped temp dir", body: `"\/var\/folders\/00\/000000000000000000000000000000\/T"`, want: 0},
		{name: "JSON-escaped temp dir leak", body: `"\/var\/folders\/3d\/private-temp\/T"`, want: 1},
		{name: "base64 JSON temp dir leak", body: `216"` + b64(`{"tmp":"\/var\/folders\/3d\/private-temp\/T"}`) + `0#`, want: 1},
		{name: "unsigned identity", body: `Signing Identity:     "Sign to Run Locally" CODE_SIGN_IDENTITY_NO\=Apple\ Development`, want: 0},
		{name: "signing identity leak", body: `Signing Identity:     "Apple Development: Jane Doe (ABCDE12345)"`, want: 1},
		{name: "escaped signing identity leak", body: `EXPANDED_CODE_SIGN_IDENTITY_NAME\=Developer\ ID\ Application:\ Jane\ Doe\ \(ABCDE12345\)`, want: 1},
		{name: "hex signing identity leak", body: hexU("iPhone Distribution: Jane Doe (ABCDE12345)"), want: 1},
		{name: "Mac Developer identity leak", body: `Signing Identity:     "Mac Developer: Jane Doe (ABCDE12345)"`, want: 1},
		{name: "installer identity leak", body: `3rd Party Mac Developer Installer: Jane Doe (ABCDE12345)`, want: 1},
		{name: "team ID leak", body: `DEVELOPMENT_TEAM\=ABCDE12345`, want: 1},
		{name: "placeholder team", body: `DEVELOPMENT_TEAM\=FAKETEAMID`, want: 0},
		{name: "allowed-prefix team collision", body: `DEVELOPMENT_TEAM\=FAKETEAMIDX`, want: 1},
		{name: "application-identifier leak", body: `"application-identifier" = "ABCDE12345.com.example.app";`, want: 1},
		{name: "placeholder application-identifier", body: `"application-identifier" = "FAKETEAMID.";`, want: 0},
		{name: "team-identifier leak", body: `"com.apple.developer.team-identifier" = ABCDE12345;`, want: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, personalData([]byte(tc.body)), tc.want)
		})
	}
}
