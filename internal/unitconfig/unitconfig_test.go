package unitconfig

import (
	"errors"
	"testing"
)

const stock = "{ path=/usr/local/bin/latch ; argv[]=/usr/local/bin/latch serve --config /etc/latch/config.yaml ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"

func TestConfigFromExecStart(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"stock unit", stock, "/etc/latch/config.yaml"},
		{"moved by an override", "{ path=/usr/local/bin/latch ; argv[]=/usr/local/bin/latch serve --config /srv/services/latch/data/config.yaml ; ignore_errors=no ; pid=0 }", "/srv/services/latch/data/config.yaml"},
		{"equals form", "{ path=/x ; argv[]=/x serve --config=/srv/a/b.yaml ; ignore_errors=no }", "/srv/a/b.yaml"},
		{"single dash", "{ path=/x ; argv[]=/x serve -config /srv/a/b.yaml ; ignore_errors=no }", "/srv/a/b.yaml"},
		{"cleaned", "{ path=/x ; argv[]=/x serve --config /srv//a/../b.yaml ; ignore_errors=no }", "/srv/b.yaml"},
		{"no config flag", "{ path=/x ; argv[]=/x serve ; ignore_errors=no }", ""},
		{"relative path", "{ path=/x ; argv[]=/x serve --config conf.yaml ; ignore_errors=no }", ""},
		{"flag without a value", "{ path=/x ; argv[]=/x serve --config ; ignore_errors=no }", ""},
		{"no unit", "", ""},
		{"not an exec line", "garbage", ""},
	} {
		if got := configFromExecStart(tc.in); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func fake(out string, err error) func() {
	old := show
	show = func(string) (string, error) { return out, err }
	return func() { show = old }
}

func TestDefaultFollowsTheUnit(t *testing.T) {
	defer fake("{ path=/x ; argv[]=/x serve --config /srv/services/latch/data/config.yaml ; ignore_errors=no }", nil)()
	if got := Default("latch.service", "/etc/latch/config.yaml", nil); got != "/srv/services/latch/data/config.yaml" {
		t.Errorf("got %q", got)
	}
}

func TestDefaultFallsBack(t *testing.T) {
	for name, tc := range map[string]struct {
		out string
		err error
	}{
		"no systemd":     {"", errors.New("not found")},
		"unknown unit":   {"", nil},
		"no --config":    {"{ path=/x ; argv[]=/x serve ; ignore_errors=no }", nil},
		"unreadable out": {"nonsense", nil},
	} {
		restore := fake(tc.out, tc.err)
		if got := Default("latch.service", "/etc/latch/config.yaml", nil); got != "/etc/latch/config.yaml" {
			t.Errorf("%s: got %q", name, got)
		}
		restore()
	}
}

func TestAGivenFlagIsNotOverridden(t *testing.T) {
	asked := false
	old := show
	show = func(string) (string, error) { asked = true; return stock, nil }
	defer func() { show = old }()
	for _, args := range [][]string{{"--config", "/a"}, {"-config", "/a"}, {"--config=/a"}, {"-config=/a"}, {"--yes", "--config", "/a"}} {
		asked = false
		if got := Default("latch.service", "/fallback", args); got != "/fallback" || asked {
			t.Errorf("%v: got %q, asked systemd %v", args, got, asked)
		}
	}
}
