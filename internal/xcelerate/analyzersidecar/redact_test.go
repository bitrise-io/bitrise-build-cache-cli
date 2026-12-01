//go:build unit

package analyzersidecar

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func TestKeyValueRedactor_MasksSecretKeyedValues(t *testing.T) {
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{
		Args: []string{
			"/usr/bin/tool",
			"API_TOKEN=abc",
			"-Dmy_password=hunter 2",
			"--oauth-client=xyz",
			"--api-key=k1",
			"--private-key=k2",
			"SWIFT_VERSION=5",
			"BITRISE_SECRET_ENV_KEY_LIST=A,B",
			"EMPTY_SECRET=",
			"/Users/me/My-Token/out.o",
			"ENV=prod API_TOKEN=x ./run",
		},
		Errors: []string{"error: rejected GITHUB_TOKEN=ghp_1 and CONFIG=Debug in /src/TokenStore.swift", "error: bad --api-key=k3"},
	}}}

	got := keyValueRedactor{}.Redact(rep)

	assert.Equal(t, []string{
		"/usr/bin/tool",
		"API_TOKEN=[REDACTED]",
		"-Dmy_password=[REDACTED]",
		"--oauth-client=[REDACTED]",
		"--api-key=[REDACTED]",
		"--private-key=[REDACTED]",
		"SWIFT_VERSION=5",
		"BITRISE_SECRET_ENV_KEY_LIST=A,B",
		"EMPTY_SECRET=",
		"/Users/me/My-Token/out.o",
		"ENV=prod API_TOKEN=[REDACTED] ./run",
	}, got.Tasks[0].Args)
	assert.Equal(t, []string{"error: rejected GITHUB_TOKEN=[REDACTED] and CONFIG=Debug in /src/TokenStore.swift", "error: bad --api-key=[REDACTED]"}, got.Tasks[0].Errors)
}

func TestKeyValueRedactor_MasksDeclaredSecretValues(t *testing.T) {
	envs := map[string]string{
		"BITRISE_SECRET_ENV_KEY_LIST": "MAPS_SDK_KEY, GH_PAT,KEYCHAIN_PASS,MATCH_PASSWORD,REPO_URL,SHORT,MISSING,EMPTY",
		"MAPS_SDK_KEY":                "AIzaFAKE123",
		"KEYCHAIN_PASS":               "password",
		"MATCH_PASSWORD":              "correct horse battery staple",
		"REPO_URL":                    "https://x-access-token:ghs_abc123@github.com/org/private.git",
		"GH_PAT":                      "ghp_fake456\n",
		"SHORT":                       "abc",
		"EMPTY":                       "",
		"APP_NAME":                    "MyApp",
	}
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{
		Args: []string{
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
		},
		Errors: []string{
			"error: 401 for Authorization: Bearer ghp_fake456",
			"error: bad -Dmy_password=hunter2",
			"error: unlock failed MATCH_PASSWORD=correct horse battery staple",
			"error: clone failed https://x-access-token:ghs_abc123@github.com/org/private.git",
		},
	}}}

	got := newKeyValueRedactor(envs).Redact(rep)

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
	assert.Equal(t, []string{
		"error: 401 for Authorization: Bearer [REDACTED]",
		"error: bad -Dmy_[REDACTED]=[REDACTED]",
		"error: unlock failed MATCH_PASSWORD=[REDACTED]",
		"error: clone failed [REDACTED]",
	}, got.Tasks[0].Errors)
}

func TestKeyValueRedactor_HoldsWhicheverRuleRunsFirst(t *testing.T) {
	const passphrase = "correct horse battery staple"
	const repoURL = "https://x-access-token:ghs_abc123@github.com/org/private.git"

	for name, tc := range map[string]struct {
		declared string
		isArg    bool
		in, want string
	}{
		// A key rule masks only part of these, so values must be masked first.
		"passphrase after a key in an error": {passphrase, false, "error: unlock failed MATCH_PASSWORD=" + passphrase, "error: unlock failed MATCH_PASSWORD=[REDACTED]"},
		"passphrase in a later argv pair":    {passphrase, true, "-DFOO=1 MATCH_PASSWORD=" + passphrase, "-DFOO=1 MATCH_PASSWORD=[REDACTED]"},
		"declared URL in an error":           {repoURL, false, "error: clone failed " + repoURL, "error: clone failed [REDACTED]"},
		"declared URL as an argument":        {repoURL, true, repoURL, "[REDACTED]"},
		// A masked value in a key must keep the key sensitive, so key rules must still see the value.
		"declared value in an argument's key": {"password", true, "-Dmy_password=hunter 2", "-Dmy_[REDACTED]=[REDACTED]"},
		"declared value in an error's key":    {"password", false, "error: bad -Dmy_password=hunter2", "error: bad -Dmy_[REDACTED]=[REDACTED]"},
		// NUL in the input only ever masks more.
		"NUL in an error":    {"", false, "error: FOO\x00=bar API_TOKEN=a\x00b", "error: FOO[REDACTED]=[REDACTED] API_TOKEN=[REDACTED]"},
		"NUL in an argument": {"", true, "-DX\x00=1", "-DX[REDACTED]=[REDACTED]"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKeyValueRedactor(map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "S", "S": tc.declared})
			task := buildanalyzer.Task{Errors: []string{tc.in}}
			if tc.isArg {
				task = buildanalyzer.Task{Args: []string{tc.in}}
			}

			got := r.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{task}}).Tasks[0]
			out := append(got.Args, got.Errors...)

			assert.Equal(t, []string{tc.want}, out)
		})
	}
}

func TestKeyValueRedactor_MasksTheLongerOfOverlappingSecrets(t *testing.T) {
	envs := map[string]string{
		"BITRISE_SECRET_ENV_KEY_LIST": "PART,WHOLE",
		"PART":                        "s3cr3t",
		"WHOLE":                       "s3cr3t-suffix",
	}
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Args: []string{"x=s3cr3t-suffix"}}}}

	assert.Equal(t, []string{"x=[REDACTED]"}, newKeyValueRedactor(envs).Redact(rep).Tasks[0].Args)
}

func TestKeyValueRedactor_MasksURLUserinfo(t *testing.T) {
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{
		Args: []string{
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
		},
		Errors: []string{
			"fatal: unable to access 'https://oauth2:glpat-1@gitlab.com/org/repo.git/': 403",
			"clone https://x-access-token:QUJDREVG=@github.com/o/r failed",
		},
	}}}

	got := keyValueRedactor{}.Redact(rep)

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
	}, got.Tasks[0].Args)
	assert.Equal(t, []string{
		"fatal: unable to access 'https://[REDACTED]@gitlab.com/org/repo.git/': 403",
		"clone https://[REDACTED]@github.com/o/r failed",
	}, got.Tasks[0].Errors)
}

func TestKeyValueRedactor_LeavesTheInputIntact(t *testing.T) {
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Args: []string{"API_TOKEN=abc"}, Errors: []string{"error: API_TOKEN=abc"}}}}

	_ = keyValueRedactor{}.Redact(rep)

	assert.Equal(t, "API_TOKEN=abc", rep.Tasks[0].Args[0])
	assert.Equal(t, "error: API_TOKEN=abc", rep.Tasks[0].Errors[0])
}

func TestKeyValueRedactor_KeepsAbsentFieldsAbsent(t *testing.T) {
	assert.Nil(t, keyValueRedactor{}.Redact(buildanalyzer.Report{}).Tasks)
	assert.Nil(t, keyValueRedactor{}.Redact(buildanalyzer.Report{Tasks: []buildanalyzer.Task{{}}}).Tasks[0].Args)
}

func TestProducer_UploadsTheRedactedReportAndKeepsTheSidecarIntact(t *testing.T) {
	rep := uploadTestReport()
	rep.Tasks[0].Args = []string{"/usr/bin/ld", "API_TOKEN=s3cr3t"}
	producer, p := newTestProducer(t, reportRunFn(rep))
	putter, sent := capturingPutter(nil)
	producer.Uploader = NewUploader(putter, uploadOn, nil, uploadTestLogger())
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-1", LogPath: logs[0]})

	want, err := json.Marshal(keyValueRedactor{}.Redact(rep))
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(*sent))
	assert.NotContains(t, string(*sent), "s3cr3t")
	assert.Equal(t, []string{"/usr/bin/ld", "API_TOKEN=s3cr3t"}, readSidecar(t, p, "inv-1").Tasks[0].Args, "the local sidecar stays unredacted")
}

type stubRedactor struct{ out buildanalyzer.Report }

func (s stubRedactor) Redact(buildanalyzer.Report) buildanalyzer.Report { return s.out }

func TestUploader_MasksTheValuesOfDeclaredSecretEnvs(t *testing.T) {
	putter, sent := capturingPutter(nil)
	envs := map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "MAPS_SDK_KEY", "MAPS_SDK_KEY": "AIzaFAKE123"}
	rep := uploadTestReport()
	rep.Tasks[0].Args = []string{`-DMAPS_SDK_KEY=@"AIzaFAKE123"`}

	logger := uploadTestLogger()
	NewUploader(putter, uploadOn, envs, logger).Upload(context.Background(), "inv-1", rep)

	assert.NotContains(t, string(*sent), "AIzaFAKE123")
	logger.AssertCalled(t, "Debugf", "Invocation details: masking %d declared secret values", 1)
}

func TestUploader_UsesTheInjectedRedactor(t *testing.T) {
	putter, sent := capturingPutter(nil)
	u := NewUploader(putter, uploadOn, nil, uploadTestLogger())
	u.Redactor = stubRedactor{out: buildanalyzer.Report{Build: buildanalyzer.BuildMeta{Title: "swapped"}}}

	u.Upload(context.Background(), "inv-1", uploadTestReport())

	assert.Contains(t, string(*sent), `"title":"swapped"`)
	assert.NotContains(t, string(*sent), "Build Foo")
}
