//go:build unit

package analyzerupload

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

func argsReport(args ...string) buildanalyzer.Report {
	return buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Args: args}}}
}

func TestRedactor_MasksSecretKeyedValues(t *testing.T) {
	rep := argsReport(
		"/usr/bin/tool",
		"API_TOKEN=abc",
		"-Dmy_password=hunter 2",
		"--oauth-client=xyz",
		"--api-key=k1",
		"--private-key=k2",
		"-DprivateKey=abc",
		"SWIFT_VERSION=5",
		"BITRISE_SECRET_ENV_KEY_LIST=A,B",
		"EMPTY_SECRET=",
		"/Users/me/My-Token/out.o",
		"ENV=prod API_TOKEN=x ./run",
		"ENV=prod API_TOKEN=abc ./up --q=a,SESSION=s",
		"https://h/x?user=a&access_token=SECRET&page=2",
		`-DCONFIG_URL="https://h/c?api_key=S"`,
		"--url=https://h/x?token=S",
		"https://h/cb?state=x#access_token=S&token_type=bearer",
		"-DFOO=1,API_KEY=abc",
		"-DFOO=1;MY_PASSWORD=p w",
		"-DFOO=1,EMPTY_SECRET=,BAR=2",
		"-DFOO=1,API_KEY=",
		"-DFOO=1;MY_PASSWORD=#hunter2",
		"-DFOO=1,API_KEY=?abc",
		"-DFOO=1&AUTH=#x",
		"-DFOO=1,API_KEY=&abc",
		"-fsanitize=address,undefined",
		"-Wl,-dead_strip,-map=/^dd/x.txt",
		"-fdebug-prefix-map=/x/AuthKit=/^src",
		"-DCHARS=a#b",
		"-DX=a?b=c",
	)

	got := Redactor{}.Redact(rep)

	assert.Equal(t, []string{
		"/usr/bin/tool",
		"API_TOKEN=[REDACTED]",
		"-Dmy_password=[REDACTED]",
		"--oauth-client=[REDACTED]",
		"--api-key=[REDACTED]",
		"--private-key=[REDACTED]",
		"-DprivateKey=[REDACTED]",
		"SWIFT_VERSION=5",
		"BITRISE_SECRET_ENV_KEY_LIST=A,B",
		"EMPTY_SECRET=",
		"/Users/me/My-Token/out.o",
		"ENV=prod API_TOKEN=[REDACTED] ./run",
		"ENV=prod API_TOKEN=[REDACTED] ./up --q=a,SESSION=[REDACTED]",
		"https://h/x?user=a&access_token=[REDACTED]",
		`-DCONFIG_URL="https://h/c?api_key=[REDACTED]`,
		"--url=https://h/x?token=[REDACTED]",
		"https://h/cb?state=x#access_token=[REDACTED]",
		"-DFOO=1,API_KEY=[REDACTED]",
		"-DFOO=1;MY_PASSWORD=[REDACTED]",
		"-DFOO=1,EMPTY_SECRET=[REDACTED]",
		"-DFOO=1,API_KEY=[REDACTED]",
		"-DFOO=1;MY_PASSWORD=[REDACTED]",
		"-DFOO=1,API_KEY=[REDACTED]",
		"-DFOO=1&AUTH=[REDACTED]",
		"-DFOO=1,API_KEY=[REDACTED]",
		"-fsanitize=address,undefined",
		"-Wl,-dead_strip,-map=/^dd/x.txt",
		"-fdebug-prefix-map=/x/AuthKit=/^src",
		"-DCHARS=a#b",
		"-DX=a?b=c",
	}, got.Tasks[0].Args)
}

func TestRedactor_KeepsRealCompilerArgs(t *testing.T) {
	// From the Nuke B1 build's compile and codesign command lines.
	args := []string{
		"-DDEBUG=1",
		"-D_LIBCPP_HARDENING_MODE=_LIBCPP_HARDENING_MODE_DEBUG",
		"-fmodules-prune-interval=86400",
		"-fmodules-prune-after=345600",
		"-Werror=return-type",
		"-Werror=objc-root-class",
		"-Werror=non-modular-include-in-framework-module",
		"-Werror=deprecated-objc-isa-usage",
		"-fmessage-length=0",
		"-fmacro-backtrace-limit=0",
		"--timestamp=none",
	}

	assert.Equal(t, args, Redactor{}.Redact(argsReport(args...)).Tasks[0].Args)
}

func TestRedactor_MasksDeclaredSecretValues(t *testing.T) {
	envs := map[string]string{
		EnvSecretKeyList: "MAPS_SDK_KEY, GH_PAT,KEYCHAIN_PASS,MATCH_PASSWORD,REPO_URL,SHORT,MISSING,EMPTY",
		"MAPS_SDK_KEY":   "AIzaFAKE123",
		"KEYCHAIN_PASS":  "password",
		"MATCH_PASSWORD": "correct horse battery staple",
		"REPO_URL":       "https://x-access-token:ghs_abc123@github.com/org/private.git",
		"GH_PAT":         "ghp_fake456\n",
		"SHORT":          "abc",
		"EMPTY":          "",
		"APP_NAME":       "MyApp",
	}
	rep := argsReport(
		`-DMAPS_SDK_KEY=@"AIzaFAKE123"`,
		"--auth-token",
		"ghp_fake456",
		"MATCH_KEYCHAIN_PASSPHRASE=hunter22",
		"FASTLANE_SESSION=s1",
		"-DAPP_NAME=MyApp",
		"-Iabc/include",
		"-Dmy_password=hunter 2",
		"-DFOO=1 MATCH_PASSWORD=correct horse battery staple",
		"https://x-access-token:ghs_abc123@github.com/org/private.git",
	)

	got := NewRedactor(envs, "").Redact(rep)

	assert.Equal(t, []string{
		`-DMAPS_SDK_KEY=@"[REDACTED]"`,
		"--auth-token",
		"[REDACTED]",
		"MATCH_KEYCHAIN_PASSPHRASE=[REDACTED]",
		"FASTLANE_SESSION=[REDACTED]",
		"-DAPP_NAME=MyApp",
		"-Iabc/include",
		"-Dmy_[REDACTED]=[REDACTED]",
		"-DFOO=1 MATCH_PASSWORD=[REDACTED]",
		"[REDACTED]",
	}, got.Tasks[0].Args)
}

func TestNewRedactor_ParsesTheDeclaredList(t *testing.T) {
	for name, tc := range map[string]struct {
		envs map[string]string
		want []string
	}{
		"no list":                {envs: map[string]string{"A": "aaaa"}},
		"empty list":             {envs: map[string]string{EnvSecretKeyList: "", "A": "aaaa"}},
		"spaces around names":    {envs: map[string]string{EnvSecretKeyList: " A , B ", "A": "aaaa", "B": "bbbbb"}, want: []string{"bbbbb", "aaaa"}},
		"missing and empty envs": {envs: map[string]string{EnvSecretKeyList: "A,MISSING,EMPTY", "A": "aaaa", "EMPTY": ""}, want: []string{"aaaa"}},
		"too short":              {envs: map[string]string{EnvSecretKeyList: "A,B", "A": "abc", "B": "abcd"}, want: []string{"abcd"}},
		"trailing newline":       {envs: map[string]string{EnvSecretKeyList: "A", "A": "abcd\n"}, want: []string{"abcd"}},
		"duplicate values":       {envs: map[string]string{EnvSecretKeyList: "A,B,A", "A": "same", "B": "same"}, want: []string{"same"}},
		"longest first":          {envs: map[string]string{EnvSecretKeyList: "A,B,C", "A": "s3cr3t", "B": "s3cr3t-suffix", "C": "zzzzzz"}, want: []string{"s3cr3t-suffix", "s3cr3t", "zzzzzz"}},
		"multi-word, only whole": {envs: map[string]string{EnvSecretKeyList: "A", "A": "open sesame12 sesame1 now"}, want: []string{"open sesame12 sesame1 now"}},
		"LF": {
			envs: map[string]string{EnvSecretKeyList: "A", "A": "line-one\nline-two"},
			want: []string{"line-one\n\nline-two", "line-one\nline-two"},
		},
		"CRLF": {
			envs: map[string]string{EnvSecretKeyList: "A", "A": "-----BEGIN PRIVATE KEY-----\r\nMIIEvQIBADANBgkq\r\n-----END PRIVATE KEY-----"},
			want: []string{
				"-----BEGIN PRIVATE KEY-----\n\nMIIEvQIBADANBgkq\n\n-----END PRIVATE KEY-----",
				"-----BEGIN PRIVATE KEY-----\r\nMIIEvQIBADANBgkq\r\n-----END PRIVATE KEY-----",
				"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkq\n-----END PRIVATE KEY-----",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, NewRedactor(tc.envs, "").secretValues)
		})
	}
}

func TestRedactor_HoldsWhicheverRuleRunsFirst(t *testing.T) {
	const passphrase = "correct horse battery staple"
	const repoURL = "https://x-access-token:ghs_abc123@github.com/org/private.git"

	for name, tc := range map[string]struct {
		declared string
		isArg    bool
		in, want string
	}{
		// A key rule masks only part of these, so values must be masked first.
		"passphrase after a key in the command": {passphrase, false, "build MATCH_PASSWORD=" + passphrase, "build MATCH_PASSWORD=[REDACTED]"},
		"passphrase in a later argv pair":       {passphrase, true, "-DFOO=1 MATCH_PASSWORD=" + passphrase, "-DFOO=1 MATCH_PASSWORD=[REDACTED]"},
		"declared URL in the command":           {repoURL, false, "build -clonedSourcePackagesDirPath " + repoURL, "build -clonedSourcePackagesDirPath [REDACTED]"},
		"declared URL as an argument":           {repoURL, true, repoURL, "[REDACTED]"},
		// A masked value in a key must keep the key sensitive, so key rules must still see the value.
		"declared value in an argument's key": {"password", true, "-Dmy_password=hunter 2", "-Dmy_[REDACTED]=[REDACTED]"},
		"declared value in the command's key": {"password", false, "build -Dmy_password=hunter2", "build -Dmy_[REDACTED]=[REDACTED]"},
		// Userinfo is found in the original text, so a declared value cannot hide it.
		"declared scheme in an argument":           {"https", true, "https://alice:p4ssw0rd@example.com/x", "[REDACTED]://[REDACTED]@example.com/x"},
		"declared scheme in the command":           {"https", false, "build https://alice:p4ssw0rd@example.com/x", "build [REDACTED]://[REDACTED]@example.com/x"},
		"declared value across the userinfo's @":   {"p4ssw0rd@example", true, "https://alice:p4ssw0rd@example.com/x", "https://[REDACTED].com/x"},
		"declared value inside the userinfo":       {"p4ssw0rd", true, "https://alice:p4ssw0rd@h/x?ref=main", "https://[REDACTED]@h/x?ref=main"},
		"declared value starting the userinfo":     {"alice:p4ss", true, "https://alice:p4ssw0rd@h/x?ref=main", "https://[REDACTED]@h/x?ref=main"},
		"declared value across the @ in a key":     {"p4ssw0rd@example", true, "https://alice:p4ssw0rd@example.com/x?ref=main", "https://[REDACTED].com/x?ref=[REDACTED]"},
		"declared value ending the userinfo match": {"pa/ss", false, "build https://alice:pa/ss@h/x", "build https://[REDACTED]@h/x"},
		// NUL in the input only ever masks more.
		"NUL in the command": {"", false, "build FOO\x00=bar API_TOKEN=a\x00b", "build FOO[REDACTED]=[REDACTED] API_TOKEN=[REDACTED]"},
		"NUL in an argument": {"", true, "-DX\x00=1", "-DX[REDACTED]=[REDACTED]"},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": tc.declared}, "")
			if tc.isArg {
				assert.Equal(t, []string{tc.want}, r.Redact(argsReport(tc.in)).Tasks[0].Args)

				return
			}

			assert.Equal(t, tc.want, r.Redact(buildanalyzer.Report{Build: buildanalyzer.BuildMeta{Command: tc.in}}).Build.Command)
		})
	}
}

func TestRedactor_MasksTheLongerOfOverlappingSecrets(t *testing.T) {
	envs := map[string]string{
		EnvSecretKeyList: "PART,WHOLE",
		"PART":           "s3cr3t",
		"WHOLE":          "s3cr3t-suffix",
	}

	assert.Equal(t, []string{"x=[REDACTED]"}, NewRedactor(envs, "").Redact(argsReport("x=s3cr3t-suffix")).Tasks[0].Args)
}

func TestRedactor_MasksURLUserinfo(t *testing.T) {
	rep := argsReport(
		"https://x-access-token:ghp_xxx@github.com/org/repo.git",
		"SENTRY_DSN=https://key@o0.ingest.sentry.io/1",
		"https://user:p@ss@host/x",
		"https://github.com/org/repo.git",
		"git@github.com:org/repo.git",
		"https://x-access-token:ghp_x@github.com/o/r.git?ref=main",
		"https://x-access-token:QUJDREVG=@github.com/o/r",
		"jdbc:sqlserver://h;password=p@ss",
		"https://u:pa;ss@host/x",
		"smb://DOMAIN;user:pw@host/share",
		"https://alice:abc;def=ghi@host.example/x",
		"JDBC:mysql://h;password=p@ss",
		"jdbc:mysql://u:pw@h/db",
		"jdbc:jtds:sqlserver://h;password=p@ss",
		"jdbc:microsoft:sqlserver://h:1433;User=u;Password=p@ss",
		"jdbc:jtds:sqlserver://u:pw@h/db",
	)

	got := Redactor{}.Redact(rep)

	assert.Equal(t, []string{
		"https://[REDACTED]@github.com/org/repo.git",
		"SENTRY_DSN=https://[REDACTED]@o0.ingest.sentry.io/1",
		"https://[REDACTED]@host/x",
		"https://github.com/org/repo.git",
		"git@github.com:org/repo.git",
		"https://[REDACTED]@github.com/o/r.git?ref=main",
		"https://[REDACTED]@github.com/o/r",
		"jdbc:sqlserver://h;password=[REDACTED]",
		"https://[REDACTED]@host/x",
		"smb://[REDACTED]@host/share",
		"https://[REDACTED]@host.example/x",
		"JDBC:mysql://h;password=[REDACTED]",
		"jdbc:mysql://[REDACTED]@h/db",
		"jdbc:jtds:sqlserver://h;password=[REDACTED]",
		"jdbc:microsoft:sqlserver://h:1433;User=u;Password=[REDACTED]",
		"jdbc:jtds:sqlserver://[REDACTED]@h/db",
	}, got.Tasks[0].Args)
}

func TestRedactor_StaysLinearInRepeatedMatches(t *testing.T) {
	for name, tc := range map[string]struct {
		r   Redactor
		arg string
	}{
		"overlapping declared values": {
			NewRedactor(map[string]string{EnvSecretKeyList: "A,B", "A": "aaaaa", "B": "aaaa"}, ""),
			strings.Repeat("a", 200_000),
		},
		"URL userinfo": {Redactor{}, strings.Repeat("a://b@ ", 50_000)},
		"doubled line breaks": {
			NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "aaaa\nbbbb"}, ""),
			strings.Repeat("aaaa\n\nbbbb\n\n", 50_000),
		},
		"declared value among URL userinfo": {
			NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "s3cr3tvalue"}, ""),
			"s3cr3tvalue " + strings.Repeat("a://b@ ", 20_000) + "a://s3cr3tvalue@ s3cr3tvalue",
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			got := tc.r.Redact(argsReport(tc.arg)).Tasks[0].Args[0]

			assert.NotContains(t, got, "aaaa")
			assert.NotContains(t, got, "://b@")
			assert.NotContains(t, got, "s3cr3t")
			assert.Less(t, time.Since(start), 3*time.Second)
		})
	}
}

func TestRedactor_RedactsTheBuildText(t *testing.T) {
	r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "s3cr3tvalue"}, "")
	rep := buildanalyzer.Report{Build: buildanalyzer.BuildMeta{
		Title:   "Building project s3cr3tvalue with scheme App",
		Scheme:  "App-s3cr3tvalue",
		Command: "build API_TOKEN=abc -scmProvider https://oauth2:glpat-1@gitlab.com/org/repo.git CONFIG=Debug FLAGS=-DA=1,AUTH_KEY=k2 LDFLAGS=-DA=1,AUTH_KEY=#k2",
	}}

	got := r.Redact(rep).Build

	assert.Equal(t, "Building project [REDACTED] with scheme App", got.Title)
	assert.Equal(t, "App-[REDACTED]", got.Scheme)
	assert.Equal(t, "build API_TOKEN=[REDACTED] -scmProvider https://[REDACTED]@gitlab.com/org/repo.git CONFIG=Debug FLAGS=-DA=1,AUTH_KEY=[REDACTED] LDFLAGS=-DA=1,AUTH_KEY=[REDACTED]", got.Command)
}

func TestRedactor_LeavesTheInputIntact(t *testing.T) {
	const raw = `{"build":{"title":"API_TOKEN=abc","scheme":"API_TOKEN=abc","command":"API_TOKEN=abc","duration":0},` +
		`"tasks":[{"key":"k","args":["API_TOKEN=abc","x"],"inputs":["/i"],"diagnostics":[{"severity":"error","message":"API_TOKEN=abc"}]},{"key":"k2"}]}`
	var rep, pristine buildanalyzer.Report
	require.NoError(t, json.Unmarshal([]byte(raw), &rep))
	require.NoError(t, json.Unmarshal([]byte(raw), &pristine))

	got := Redactor{}.Redact(rep)
	got.Tasks[0].Args[1] = "changed"
	got.Tasks[1].Key = "changed"
	got.Tasks[0].Diagnostics[0].File = "/elsewhere"

	assert.Equal(t, pristine, rep)
	assert.Equal(t, "API_TOKEN=[REDACTED]", got.Tasks[0].Diagnostics[0].Message)
	assert.Equal(t, "API_TOKEN=[REDACTED]", got.Tasks[0].Args[0])
	assert.Equal(t, "API_TOKEN=[REDACTED]", got.Build.Command)
}

func TestRedactor_KeepsAbsentFieldsAbsent(t *testing.T) {
	assert.Nil(t, Redactor{}.Redact(buildanalyzer.Report{}).Tasks)
	assert.Equal(t, []buildanalyzer.Task{}, Redactor{}.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{}}).Tasks)
	assert.Nil(t, Redactor{}.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{{}}}).Tasks[0].Args)
	assert.Equal(t, []string{}, Redactor{}.Redact(argsReport([]string{}...)).Tasks[0].Args)
	assert.Nil(t, Redactor{}.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{{}}}).Tasks[0].Diagnostics)
	assert.Empty(t, Redactor{}.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{{}}}).Tasks[0].Output)
}

func TestRedactor_RedactsTheTasksDiagnosticsAndOutput(t *testing.T) {
	const home = "/Users/fixture-user"
	r := NewRedactor(map[string]string{EnvSecretKeyList: "DECLARED", "DECLARED": "declared-value"}, home)
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{
		Diagnostics: []buildanalyzer.Diagnostic{{Severity: buildanalyzer.DiagnosticError, Message: "failed with declared-value at " + home + "/App API_KEY=abc", File: home + "/App/A.swift"}},
		Output:      "curl https://user:pass@example.com/x\nSESSION=s3cr3t declared-value\n" + home + "/App\n",
	}}}

	got := r.Redact(rep).Tasks[0]

	assert.Equal(t, "failed with [REDACTED] at /^home/App API_KEY=[REDACTED]", got.Diagnostics[0].Message)
	assert.Equal(t, home+"/App/A.swift", got.Diagnostics[0].File, "a path is normalized, never masked")
	assert.Equal(t, "curl https://[REDACTED]@example.com/x\nSESSION=[REDACTED] [REDACTED]\n/^home/App\n", got.Output)
}

// The analyzer cuts a failed task's output at a whitespace, so a secret the cut runs through leaves no part for the redactor to miss.
func TestRedactor_NoPartOfASecretTheOutputCutRunsThroughSurvives(t *testing.T) {
	const (
		secret = "declared-secret-value-0123456789"
		base   = 812533954.0
	)
	suffix := " " + strings.Repeat("b", 4096-len(secret)/2-1)
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      strings.Repeat("a", 5000) + " " + secret + suffix,
	}}))
	rep, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	require.True(t, rep.Tasks[0].OutputTruncated)

	got := NewRedactor(map[string]string{EnvSecretKeyList: "DECLARED", "DECLARED": secret}, "").Redact(rep).Tasks[0].Output

	assert.NotEmpty(t, got)
	for n := minSecretValueLen; n < len(secret); n++ {
		assert.NotContains(t, got, secret[len(secret)-n:], "the secret's last %d bytes", n)
	}
}

func pemKey(eol string) string {
	lines := []string{"-----BEGIN PRIVATE KEY-----"}
	for i := range 6 {
		lines = append(lines, fmt.Sprintf("MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC%013d", i))
	}

	return strings.Join(append(lines, "-----END PRIVATE KEY-----"), eol)
}

// piecesOf is what a cut at a whitespace can leave of secret: its words of 8+ characters, less PEM armour's dashes.
func piecesOf(secret string) []string {
	var pieces []string
	for piece := range strings.FieldsSeq(secret) {
		if piece = strings.Trim(piece, "-"); len(piece) >= 8 {
			pieces = append(pieces, piece)
		}
	}

	return pieces
}

// xcodeStored is text with each \n as eol, a form Xcode may store a printed line break in.
func xcodeStored(text, eol string) string {
	return strings.ReplaceAll(text, "\n", eol)
}

func TestRedactor_NoPieceOfAMultiWordSecretACutRunsThroughSurvives(t *testing.T) {
	const (
		passphrase = "vault-alpha-0001 vault-bravo-0002 vault-charlie-0003 vault-delta-0004"
		account    = "{\n  \"type\": \"service_account_0123\",\n  \"private_key_id\": \"0123456789abcdef0123\",\n" +
			"  \"client_email\": \"ci@proj.iam.gserviceaccount.com\",\n  \"token_uri\": \"https://oauth2.googleapis.com/token\"\n}"
		base       = 812533954.0
		outputCap  = 4096
		messageCap = 1024
	)
	key := pemKey("\r\n")
	straddleOutput := func(secret, joiner string) string {
		return strings.Repeat("a", 5000) + " " + secret + joiner + strings.Repeat("b", outputCap-len(secret)/2-1)
	}
	straddleMessage := func(secret string) string {
		return strings.Repeat("w ", (messageCap-len(secret)/2)/2) + secret + " end"
	}
	section := func(i int, text, message string) slftest.Section {
		return slftest.Section{
			Title:     fmt.Sprint("Run script ", i),
			Signature: fmt.Sprintf("PhaseScriptExecution Run%d /dd/Script.sh (in target 'App' from project 'App')", i),
			Started:   base + 1,
			Stopped:   base + 2,
			Ints:      []int64{1, 0, 0, 0},
			Text:      text,
			Messages:  []slftest.Message{{Title: message, Severity: 2}},
		}
	}
	// Xcode stores a printed \n as \r, and a \r\n as \r or \r\r: which one is not captured.
	echoed := []struct{ text, eol string }{
		{pemKey("\r"), "\r"},
		{pemKey("\r\r"), "\r\r"},
		{passphrase, " "},
		{xcodeStored(account, "\r"), "\r"},
		{xcodeStored(account, "\r\r"), "\r\r"},
	}
	sections := make([]slftest.Section, 0, len(echoed))
	for i, e := range echoed {
		sections = append(sections, section(i+1, straddleOutput(e.text, e.eol), straddleMessage(e.text)))
	}
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, sections))
	r := NewRedactor(map[string]string{EnvSecretKeyList: "KEY,PASSPHRASE,ACCOUNT", "KEY": key, "PASSPHRASE": passphrase, "ACCOUNT": account}, "")
	raw, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	masked, err := buildanalyzer.ReadReport(path, r.MaskDeclared)
	require.NoError(t, err)

	got := r.Redact(masked)

	for i, e := range echoed {
		pieces := piecesOf(e.text)
		cut := raw.Tasks[i]
		require.True(t, cut.OutputTruncated)
		require.Len(t, cut.Diagnostics, 1)
		require.Contains(t, cut.Output, pieces[len(pieces)-1], "the output cut runs through the secret")
		require.NotContains(t, cut.Output, pieces[0], "the output cut runs through the secret")
		require.Contains(t, cut.Diagnostics[0].Message, pieces[0], "the message cut runs through the secret")
		require.NotContains(t, cut.Diagnostics[0].Message, pieces[len(pieces)-1], "the message cut runs through the secret")

		task := got.Tasks[i]
		for name, text := range map[string]string{"output": task.Output, "message": task.Diagnostics[0].Message} {
			for _, piece := range pieces {
				assert.NotContains(t, text, piece, "%s of %s", name, task.Key)
			}
		}
	}
}

func TestRedactor_NoPieceOfADeclaredValueACutThroughASpacedRootLeavesSurvives(t *testing.T) {
	const (
		base       = 812533954.0
		outputCap  = 4096
		messageCap = 1024
	)
	for name, tc := range map[string]struct {
		roots         prefixmap.Roots
		value, marker string
		// rendered is what only a cut, then NormalizePaths, writes of the value.
		rendered string
	}{
		"a project dir with a space": {
			roots:    prefixmap.Roots{Home: "/Users/u", ProjectDir: "/Users/u/My Project"},
			value:    "backup /Users/u/My Project/vault-password-0123456789 suffix",
			marker:   "vault-password",
			rendered: "/^src/vault-password-0123456789",
		},
		"a cut inside the project dir leaves the spaced home": {
			roots:    prefixmap.Roots{Home: "/Users/John Doe", ProjectDir: "/Users/John Doe/Vault-0123456789 copy"},
			value:    "open /Users/John Doe/Vault-0123456789 copy/key.p8 now",
			marker:   "Vault-0123456789",
			rendered: "/^home/Vault-0123456789",
		},
		"a cut inside the project dir starts in the spaced home": {
			roots:    prefixmap.Roots{Home: "/Users/John Doe", ProjectDir: "/Volumes/Macintosh HD/Users/John Doe/App"},
			value:    "ls /Volumes/Macintosh HD/Users/John Doe/App/key-0123456789abcdef",
			marker:   "0123456789abcdef",
			rendered: "HD/^home/App/key-0123456789abcdef",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// One task per whitespace in the value: its message is cut back to it, its output from past it.
			var sections []slftest.Section
			for w, c := range tc.value {
				if c != ' ' {
					continue
				}
				message := strings.Repeat("x", messageCap-w-1) + " " + tc.value + " end"
				output := strings.Repeat("a", 5000) + " " + tc.value + " " + strings.Repeat("b", outputCap+w-len(tc.value))
				sections = append(sections, slftest.Section{
					Title:     fmt.Sprint("Run script ", w),
					Signature: fmt.Sprintf("PhaseScriptExecution Run%d /dd/Script.sh (in target 'App' from project 'App')", w),
					Started:   base + 1,
					Stopped:   base + 2,
					Ints:      []int64{1, 0, 0, 0},
					Text:      output,
					Messages:  []slftest.Message{{Title: message, Severity: 2}},
				})
			}
			path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, sections))
			r := NewRedactor(map[string]string{EnvSecretKeyList: "VALUE", "VALUE": tc.value}, tc.roots.Home)
			raw, _, err := buildanalyzer.Run(t.Context(), path, buildanalyzer.RunOptions{Roots: tc.roots})
			require.NoError(t, err)
			masked, _, err := buildanalyzer.Run(t.Context(), path, buildanalyzer.RunOptions{Roots: tc.roots, MaskText: r.MaskDeclared})
			require.NoError(t, err)

			got := r.Redact(masked)

			rendered := false
			for i, task := range raw.Tasks {
				require.True(t, task.OutputTruncated)
				require.Len(t, task.Diagnostics, 1)
				for name, text := range map[string][2]string{
					"output":  {task.Output, got.Tasks[i].Output},
					"message": {task.Diagnostics[0].Message, got.Tasks[i].Diagnostics[0].Message},
				} {
					require.NotContains(t, text[0], tc.value, "the %s cut runs through the value", name)
					rendered = rendered || strings.Contains(text[0], tc.rendered)
					assert.NotContains(t, strings.TrimRight(strings.TrimLeft(text[1], "x "), "b "), tc.marker, "%s of %s", name, sections[i].Title)
				}
			}
			require.True(t, rendered, "a cut, then NormalizePaths, writes %q", tc.rendered)
		})
	}
}

func TestRedactor_MaskDeclaredMasksOnlyTheDeclaredValues(t *testing.T) {
	r := NewRedactor(map[string]string{
		EnvSecretKeyList: "KEY,PART,WHOLE,TOKEN",
		"KEY":            pemKey("\r\n"),
		"PART":           "open sesame",
		"WHOLE":          "open sesame now",
		"TOKEN":          "s3cr3t-suffix",
	}, "/Users/u")
	const rest = " s3cr3t-suffix /Users/u/x API_TOKEN=abc https://u:p@h/x"

	assert.Equal(t, "[REDACTED] [REDACTED] [REDACTED]"+strings.Replace(rest, "u:p", userinfoMark, 1), r.MaskDeclared("open sesame "+pemKey("\n")+" open sesame now"+rest))
	assert.Equal(t, rest, NewRedactor(map[string]string{EnvSecretKeyList: "TOKEN", "TOKEN": "s3cr3t-suffix"}, "").MaskDeclared(rest), "a cut never splits a whitespace-free value")
	assert.Equal(t, rest, Redactor{}.MaskDeclared(rest))

	lines := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "line-one\nline-two"}, "")
	assert.Equal(t, "x\n[REDACTED]\n[REDACTED]\nline-one\n\n\nline-two", lines.MaskDeclared("x\nline-one\nline-two\nline-one\n\nline-two\nline-one\n\n\nline-two"))
}

func TestRedactor_NoPartOfALongerValueASpacedOneOverlapsSurvives(t *testing.T) {
	const (
		spaced = "open sesame"
		long   = "sesame-key-0123456789"
		text   = "open sesame-key-0123456789"
		base   = 812533954.0
	)
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      text + "\r",
		Messages:  []slftest.Message{{Title: text, Severity: 2}},
	}}))
	roots := prefixmap.Roots{Home: "/Users/u"}
	r := NewRedactor(map[string]string{EnvSecretKeyList: "A,B", "A": spaced, "B": long}, roots.Home)
	masked, _, err := buildanalyzer.Run(t.Context(), path, buildanalyzer.RunOptions{Roots: roots, MaskText: r.MaskDeclared})
	require.NoError(t, err)

	got := r.Redact(masked)

	assert.Equal(t, "open [REDACTED]\n", got.Tasks[0].Output)
	assert.NotContains(t, got.Tasks[0].Diagnostics[0].Message, "key-0123456789")
}

func TestRedactor_NoURLUserinfoAMaskedSchemeHidesSurvives(t *testing.T) {
	const (
		text = "fetch https://alice:p4ssw0rd@example.com/x"
		base = 812533954.0
	)
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      text + "\r",
		Messages:  []slftest.Message{{Title: text, Severity: 2}},
	}}))
	roots := prefixmap.Roots{Home: "/Users/u"}
	r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "fetch https"}, roots.Home)
	masked, _, err := buildanalyzer.Run(t.Context(), path, buildanalyzer.RunOptions{Roots: roots, MaskText: r.MaskDeclared})
	require.NoError(t, err)

	got := r.Redact(masked).Tasks[0]

	assert.Equal(t, "[REDACTED]://[REDACTED]@example.com/x\n", got.Output)
	require.Len(t, got.Diagnostics, 1)
	assert.Equal(t, "[REDACTED]://[REDACTED]@example.com/x", got.Diagnostics[0].Message)
}

func TestRedactor_CopiesNoTextWithoutADeclaredValue(t *testing.T) {
	r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "open sesame"}, "")
	text := strings.Repeat("/Users/u/src/app/A.swift:1: error ", 1000)

	assert.Zero(t, testing.AllocsPerRun(10, func() { r.MaskDeclared(text) }))
}

func TestRedactor_KeepsAKeyMaskDeclaredMaskedSensitive(t *testing.T) {
	r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": "pass word"}, "")
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Output: r.MaskDeclared("build -Dmy_pass word=hunter2")}}}

	assert.Equal(t, "build -Dmy_[REDACTED]=[REDACTED]", r.Redact(rep).Tasks[0].Output)
}

// Keys and paths are referenced byte for byte, so only the text a cut runs through is masked before it.
func TestRedactor_MaskDeclaredLeavesTheKeysAndPathsRunReads(t *testing.T) {
	const (
		secret = "vault dir 0123456789"
		base   = 812533954.0
	)
	signature := "PhaseScriptExecution Run /src/" + secret + "/Script.sh (in target 'App' from project 'App')"
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: signature,
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      "+ cd /src/" + secret + "\n",
		Messages: []slftest.Message{{
			Title:    "failed in /src/" + secret,
			Severity: 2,
			Location: &slftest.Location{URL: "file:///src/" + url.PathEscape(secret) + "/A.swift", StartingLine: 1, StartingColumn: 1, EndingLine: 1, EndingColumn: 1, CharacterRangeEnd: -1},
		}},
	}}))
	r := NewRedactor(map[string]string{EnvSecretKeyList: "S", "S": secret}, "")

	rep, err := buildanalyzer.ReadReport(path, r.MaskDeclared)
	require.NoError(t, err)

	task := rep.Tasks[0]
	assert.Equal(t, signature, task.Key)
	assert.Equal(t, "/src/"+secret+"/A.swift", task.Diagnostics[0].File)
	assert.Equal(t, "failed in /src/[REDACTED]", task.Diagnostics[0].Message)
	assert.Equal(t, "+ cd /src/[REDACTED]\n", task.Output)
}

func TestRedactor_ScrubsAHomeDirAMessageCutEndsAt(t *testing.T) {
	const (
		home       = "/Users/u"
		base       = 812533954.0
		messageCap = 1024
	)
	message := strings.Repeat("w ", (messageCap-len(home))/2) + home + " " + strings.Repeat("x", 100)
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Messages:  []slftest.Message{{Title: message, Severity: 2}},
	}}))
	rep, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	require.Len(t, rep.Tasks[0].Diagnostics, 1)
	require.Contains(t, rep.Tasks[0].Diagnostics[0].Message, home, "the cut keeps the home dir")

	scrubbed := NewRedactor(nil, home).Redact(rep)
	assert.NotContains(t, scrubbed.Tasks[0].Diagnostics[0].Message, home, "the home scrub")

	rep.NormalizePaths(prefixmap.Roots{Home: home})
	assert.NotContains(t, rep.Tasks[0].Diagnostics[0].Message, home, "NormalizePaths")
}

func TestRedactor_MasksAMultiLineSecretDeclaredWithCRLF(t *testing.T) {
	r := NewRedactor(map[string]string{EnvSecretKeyList: "KEY", "KEY": pemKey("\r\n")}, "")
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Output: "before\n" + pemKey("\n") + "\nafter\n"}}}

	assert.Equal(t, "before\n[REDACTED]\nafter\n", r.Redact(rep).Tasks[0].Output)
}

func TestRedactor_MasksACRLFSecretAFailedScriptEchoesBelowTheCaps(t *testing.T) {
	const base = 812533954.0
	key := pemKey("\r\n")
	// Each form Xcode may store a printed \r\n as.
	for _, eol := range []string{"\r", "\r\r"} {
		t.Run(fmt.Sprintf("%q", eol), func(t *testing.T) {
			path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
				Title:     "Run script",
				Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
				Started:   base + 1,
				Stopped:   base + 2,
				Ints:      []int64{1, 0, 0, 0},
				Text:      xcodeStored("+ cat key.pem\n"+pemKey("\n")+"\nfailed\n", eol),
				Messages:  []slftest.Message{{Title: xcodeStored("bad key:\n"+pemKey("\n"), eol), Severity: 2}},
			}}))
			rep, err := buildanalyzer.ReadReport(path, nil)
			require.NoError(t, err)
			task := rep.Tasks[0]
			nl := buildanalyzer.NormalizeNewlines(eol)
			require.True(t, task.Failed)
			require.False(t, task.OutputTruncated)
			require.Len(t, task.Diagnostics, 1)
			require.Contains(t, task.Output, pemKey(nl), "the analysis normalizes the line endings")
			require.Contains(t, task.Diagnostics[0].Message, pemKey(nl), "the analysis normalizes the line endings")

			got := NewRedactor(map[string]string{EnvSecretKeyList: "KEY", "KEY": key}, "").Redact(rep).Tasks[0]

			assert.Equal(t, "+ cat key.pem"+nl+"[REDACTED]"+nl+"failed"+nl, got.Output)
			assert.Equal(t, "bad key:"+nl+"[REDACTED]", got.Diagnostics[0].Message)
		})
	}
}

func TestRedactor_MasksADeclaredValueAsNormalizePathsRewroteIt(t *testing.T) {
	const (
		home      = "/Users/u"
		backup    = "backup " + home + "/vault-password-0123456789"
		inProject = home + "/src/app/.secrets/token-0123456789"
	)
	rep := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Command: "restore " + inProject},
		Tasks: []buildanalyzer.Task{{
			Args:        []string{"-key", inProject},
			Diagnostics: []buildanalyzer.Diagnostic{{Message: "restore failed: " + backup}, {Message: "missing " + inProject}},
			Output:      "+ " + backup + "\n",
		}},
	}
	rep.NormalizePaths(prefixmap.Roots{Home: home, ProjectDir: home + "/src/app"})
	require.Equal(t, "restore failed: backup /^home/vault-password-0123456789", rep.Tasks[0].Diagnostics[0].Message)
	require.Equal(t, "missing /^src/.secrets/token-0123456789", rep.Tasks[0].Diagnostics[1].Message)

	got := NewRedactor(map[string]string{EnvSecretKeyList: "BACKUP,TOKEN", "BACKUP": backup, "TOKEN": inProject}, home).Redact(rep)

	task := got.Tasks[0]
	assert.Equal(t, "restore [REDACTED]", got.Build.Command)
	assert.Equal(t, []string{"-key", "[REDACTED]"}, task.Args)
	assert.Equal(t, "restore failed: [REDACTED]", task.Diagnostics[0].Message)
	assert.Equal(t, "missing [REDACTED]", task.Diagnostics[1].Message)
	assert.Equal(t, "+ [REDACTED]\n", task.Output)
}

func TestRedactor_KeepsTheRootADeclaredValueIsAlone(t *testing.T) {
	const project = "/Users/u/src/app"
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Output: project + "/App.swift:1: error"}}}
	rep.NormalizePaths(prefixmap.Roots{ProjectDir: project})

	got := NewRedactor(map[string]string{EnvSecretKeyList: "DIR", "DIR": project}, "").Redact(rep)

	assert.Equal(t, "/^src/App.swift:1: error", got.Tasks[0].Output)
}

func TestRedactor_KeepsTheRootsDeclaredValuesAreInMessageAndOutput(t *testing.T) {
	const (
		home    = "/Users/vagrant"
		project = home + "/git/MyAppName"
		base    = 812533954.0
	)
	text := "error: " + project + "/Sources/A.swift:1 " + home + "/Library/x"
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      text + "\r",
		Messages:  []slftest.Message{{Title: text, Severity: 2}},
	}}))
	r := NewRedactor(map[string]string{EnvSecretKeyList: "DIR,APP,USER,PHRASE", "DIR": project, "APP": "MyAppName", "USER": "vagrant", "PHRASE": "open sesame"}, home)

	rep, _, err := buildanalyzer.Run(t.Context(), path, buildanalyzer.RunOptions{Roots: prefixmap.Roots{Home: home, ProjectDir: project}, MaskText: r.MaskDeclared})
	require.NoError(t, err)

	task := r.Redact(rep).Tasks[0]
	assert.Equal(t, "error: /^src/Sources/A.swift:1 /^home/Library/x\n", task.Output)
	require.Len(t, task.Diagnostics, 1)
	assert.Equal(t, "error: /^src/Sources/A.swift:1 /^home/Library/x", task.Diagnostics[0].Message)
}

func TestRedactor_ScrubsTheHomeDir(t *testing.T) {
	for name, tc := range map[string]struct {
		home, in, want string
	}{
		"file URL":                    {"/Users/u", "file:///Users/u/Nuke/x.swift", "file:///^home/Nuke/x.swift"},
		"percent-encoded file URL":    {"/Users/John Doe", "file:///Users/John%20Doe/Nuke/x", "file:///^home/Nuke/x"},
		"raw home with a space":       {"/Users/John Doe", "/Users/John Doe/Nuke/x", "/^home/Nuke/x"},
		"bare path":                   {"/Users/u", "-I/Users/u/inc", "-I/^home/inc"},
		"home itself":                 {"/Users/u", "/Users/u", "/^home"},
		"quoted":                      {"/Users/u", "'/Users/u'", "'/^home'"},
		"trailing slash in home":      {"/Users/u/", "/Users/u/x", "/^home/x"},
		"every occurrence":            {"/Users/u", "/Users/u/a:/Users/u/b", "/^home/a:/^home/b"},
		"file URL with a query":       {"/Users/u", "file:///Users/u?mode=ro", "file:///^home?mode=ro"},
		"file URL with a fragment":    {"/Users/u", "file:///Users/u#section", "file:///^home#section"},
		"URL query value":             {"/Users/u", "https://h/x?path=/Users/u&mode=1", "https://h/x?path=/^home&mode=1"},
		"longer user name untouched":  {"/Users/u", "/Users/u2/x /Users/u.bak", "/Users/u2/x /Users/u.bak"},
		"encoded slashes":             {"/Users/u", "https://h/x?path=%2FUsers%2Fu%2FApp", "https://h/x?path=/^home%2FApp"},
		"lowercase escapes":           {"/Users/u", "?path=%2fUsers%2fu%2fApp", "?path=/^home%2fApp"},
		"mixed escapes":               {"/Users/u", "?a=%2FUsers%2fu%2F&b=/Users%2Fu/x", "?a=/^home%2F&b=/^home/x"},
		"encoded home ends the value": {"/Users/u", "?path=%2FUsers%2Fu&mode=1", "?path=/^home&mode=1"},
		"encoded space":               {"/Users/John Doe", "?path=%2FUsers%2FJohn%20Doe%2FApp", "?path=/^home%2FApp"},
		"form-encoded space":          {"/Users/John Doe", "?path=%2FUsers%2FJohn+Doe%2FApp", "?path=/^home%2FApp"},
		"encoded longer user name":    {"/Users/u", "?a=%2FUsers%2Fu2%2Fx&b=%2FUsers%2Fu%32", "?a=%2FUsers%2Fu2%2Fx&b=%2FUsers%2Fu%32"},
		"plus in the home":            {"/Users/a+b", "/Users/a+b/x %2FUsers%2Fa%2Bb", "/^home/x /^home"},
		"percent in the home":         {"/Users/a%b", "/Users/a%b/x file:///Users/a%25b/App", "/^home/x file:///^home/App"},
		"percent-encoded percent":     {"/Users/a%b", "?path=%2FUsers%2Fa%25b%2FApp", "?path=/^home%2FApp"},
		"empty home is a no-op":       {"", "/Users/u/x", "/Users/u/x"},
		"root home is a no-op":        {"/", "/Users/u/x", "/Users/u/x"},
		"relative home is a no-op":    {"Users/u", "/Users/u/x", "/Users/u/x"},
		"after a redacted secret key": {"/Users/u", "API_TOKEN=/Users/u/t", "API_TOKEN=[REDACTED]"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, []string{tc.want}, NewRedactor(nil, tc.home).Redact(argsReport(tc.in)).Tasks[0].Args)
		})
	}
}

func TestRedactor_ScrubsTheHomeDirFromTheBuildText(t *testing.T) {
	rep := buildanalyzer.Report{Build: buildanalyzer.BuildMeta{
		Title:   "Building /Users/John Doe/App",
		Scheme:  "file:///Users/John%20Doe/App",
		Command: "build -project /Users/John Doe/App.xcodeproj",
	}}

	got := NewRedactor(nil, "/Users/John Doe").Redact(rep).Build

	assert.Equal(t, "Building /^home/App", got.Title)
	assert.Equal(t, "file:///^home/App", got.Scheme)
	assert.Equal(t, "build -project /^home/App.xcodeproj", got.Command)
}

func TestRedactor_SecretValueCount(t *testing.T) {
	assert.Zero(t, NewRedactor(nil, "").SecretValueCount())
	assert.Equal(t, 2, NewRedactor(map[string]string{
		EnvSecretKeyList: "A, B,C,D,MISSING",
		"A":              "secret-one",
		"B":              "secret-two",
		"C":              "secret-one",
		"D":              "abc",
		"E":              "secret-one",
	}, "").SecretValueCount(), "distinct values of 4+ characters")
}
