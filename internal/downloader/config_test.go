package downloader

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

const validRecommended = `{
	"username": "u", "password": "p",
	"platforms": ["Linux x86-64"],
	"target_dir": "/patches",
	"ignored_releases": ["19\\.2[0-9]"],
	"ignored_description_words": ["OLAP"]
}`

func TestLoadConfigValidRecommended(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, validRecommended), false)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Username != "u" || cfg.TargetDir != "/patches" || len(cfg.Platforms) != 1 {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if len(cfg.IgnoredReleases) != 1 || len(cfg.IgnoredDescriptionWords) != 1 {
		t.Errorf("ignored lists not loaded: %+v", cfg)
	}
}

func TestLoadConfigPatchListModeSkipsIgnored(t *testing.T) {
	body := `{"username": "u", "password": "p",
		"platforms": [], "target_dir": "/patches"}`
	if _, err := LoadConfig(writeConfig(t, body), true); err != nil {
		t.Fatalf("patch-list mode should not require ignored_*: %v", err)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := []struct {
		name    string
		body    *string // nil = missing file
		list    bool
		wantSub string
	}{
		{"missing file", nil, false, "Invalid config file"},
		{"malformed", strptr(`{oops`), false, "Invalid config file"},
		{"null doc", strptr(`null`), false, "Invalid config file"},
		{"missing key", strptr(`{"username":"u","password":"p","platforms":[]}`), false, "missing key: target_dir"},
		{"platforms type", strptr(`{"username":"u","password":"p","platforms":"x","target_dir":"/t","ignored_releases":[],"ignored_description_words":[]}`), false, "'platforms' must be a list of strings"},
		{"platforms null", strptr(`{"username":"u","password":"p","platforms":null,"target_dir":"/t","ignored_releases":[],"ignored_description_words":[]}`), false, "'platforms' must be a list of strings"},
		{"platforms item", strptr(`{"username":"u","password":"p","platforms":["ok",7],"target_dir":"/t","ignored_releases":[],"ignored_description_words":[]}`), false, "'platforms' must be a list of strings"},
		{"target empty", strptr(`{"username":"u","password":"p","platforms":[],"target_dir":"  ","ignored_releases":[],"ignored_description_words":[]}`), false, "'target_dir' must be a non-empty string"},
		{"ignored missing", strptr(`{"username":"u","password":"p","platforms":[],"target_dir":"/t"}`), false, "'ignored_releases' must be a list of regex strings"},
		{"ignored type", strptr(`{"username":"u","password":"p","platforms":[],"target_dir":"/t","ignored_releases":{},"ignored_description_words":[]}`), false, "'ignored_releases' must be a list of regex strings"},
		{"bad regex", strptr(`{"username":"u","password":"p","platforms":[],"target_dir":"/t","ignored_releases":["([unclosed"],"ignored_description_words":[]}`), false, "bad regex in 'ignored_releases'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if c.body != nil {
				if err := os.WriteFile(path, []byte(*c.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := LoadConfig(path, c.list)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), c.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), c.wantSub)
			}
		})
	}
}

func strptr(s string) *string { return &s }

// TestLoadConfigRejectsNullStrings: `"username": null` unmarshals
// into a string as a silent no-op, which would connect as an empty
// user. Each string field must reject it explicitly.
func TestLoadConfigRejectsNullStrings(t *testing.T) {
	base := func(u, p, td string) string {
		return fmt.Sprintf(`{"username":%s,"password":%s,"platforms":[],"target_dir":%s,`+
			`"ignored_releases":[],"ignored_description_words":[]}`, u, p, td)
	}
	for _, tc := range []struct{ name, body string }{
		{"null username", base("null", `"pw"`, `"/tmp"`)},
		{"null password", base(`"user"`, "null", `"/tmp"`)},
		{"null target_dir", base(`"user"`, `"pw"`, "null")},
		{"number username", base("123", `"pw"`, `"/tmp"`)},
		{"null platforms", `{"username":"u","password":"p","platforms":null,"target_dir":"/tmp",` +
			`"ignored_releases":[],"ignored_description_words":[]}`},
	} {
		path := writeConfig(t, tc.body)
		if _, err := LoadConfig(path, false); err == nil {
			t.Errorf("%s: expected an error, got nil", tc.name)
		}
	}
}

func TestResolveUsername(t *testing.T) {
	if got := ResolveUsername("cli", "json"); got != "cli" {
		t.Errorf("got %q, want cli", got)
	}
	if got := ResolveUsername("", "json"); got != "json" {
		t.Errorf("got %q, want json", got)
	}
}

func TestResolvePassword(t *testing.T) {
	if got, _ := ResolvePassword("secret", "json", nil); got != "secret" {
		t.Errorf("got %q, want secret", got)
	}
	if got, _ := ResolvePassword("", "json", nil); got != "json" {
		t.Errorf("got %q, want json", got)
	}
	prompted := false
	got, err := ResolvePassword("*", "json", func() (string, error) {
		prompted = true
		return "typed", nil
	})
	if err != nil || got != "typed" || !prompted {
		t.Errorf("prompt path: got %q, %v, prompted=%v", got, err, prompted)
	}
	if _, err := ResolvePassword("*", "json", func() (string, error) {
		return "", errors.New("no tty")
	}); err == nil {
		t.Error("expected prompt error, got nil")
	}
}

// TestResolvePasswordEnvPrecedence: -p > ORACLE_PASSWORD > config.json.
func TestResolvePasswordEnvPrecedence(t *testing.T) {
	noPrompt := func() (string, error) {
		t.Error("must not prompt when a password is available")
		return "", nil
	}
	// env wins over config.
	t.Setenv(EnvPassword, "from-env")
	got, err := ResolvePassword("", "from-json", noPrompt)
	if err != nil || got != "from-env" {
		t.Errorf("env precedence: got %q, %v", got, err)
	}
	// flag wins over env.
	got, err = ResolvePassword("from-flag", "from-json", noPrompt)
	if err != nil || got != "from-flag" {
		t.Errorf("flag precedence: got %q, %v", got, err)
	}
	// config is the last resort.
	t.Setenv(EnvPassword, "")
	got, err = ResolvePassword("", "from-json", noPrompt)
	if err != nil || got != "from-json" {
		t.Errorf("config fallback: got %q, %v", got, err)
	}
}
