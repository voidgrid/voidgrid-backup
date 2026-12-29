package engine

import (
	"encoding/hex"
	"os/exec"
	"strings"
	"testing"
)

func TestSumIn(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	name := "p/abc/def.f"
	for out, found := range map[string]bool{
		sum + "  /repo/p/abc/def.f\n":                  true,
		sum + " */repo/p/abc/def.f\n":                  true,
		sum + "  p/abc/def.f":                          true,
		"\\" + sum + "  /a\\\\b/p/abc/def.f\n":         true,
		"SHA256 (/repo/p/abc/def.f) = " + sum + "\n":   true,
		"motd\n" + sum + "  /repo/p/abc/def.f\r\n":     true,
		sum + "  /repo/p/abc/other.f\n":                false,
		sum[:40] + "  /repo/p/abc/def.f\n":             false,
		sum + "ab  /repo/p/abc/def.f\n":                false,
		"sha256sum: /repo/p/abc/def.f: no such file\n": false,
		"": false,
	} {
		if got := hex.EncodeToString(sumIn(out, name)); (got == sum) != found || (!found && got != "") {
			t.Errorf("%q: %q", out, got)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for _, p := range []string{"plain/path-1.f", "with space", "it's", `a"b$c;d`, "-rf", "~x", "*"} {
		out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(p)).Output()
		if err != nil || strings.TrimPrefix(string(out), "./") != p {
			t.Errorf("%q came out as %q (%v)", p, out, err)
		}
	}
	if q := shellQuote("repo/p/a.f"); q != "repo/p/a.f" {
		t.Errorf("a plain path was changed: %s", q)
	}
}
