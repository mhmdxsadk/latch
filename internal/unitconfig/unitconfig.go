// Package unitconfig finds the config file a systemd service starts with, so
// the command line tools read the same file as the service without being told
// where it is. The unit is the one place that says: an override that moves the
// config only has to change ExecStart.
package unitconfig

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// timeout bounds the question to systemd.
const timeout = 3 * time.Second

// show asks systemd for a unit's ExecStart. Tests replace it.
var show = func(unit string) (string, error) {
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, systemctl, "show", "--property=ExecStart", "--value", unit).Output() //nolint:gosec // fixed arguments, the unit name is a constant of the caller
	return string(out), err
}

// Default is the config path a command should use when its --config flag is
// not given: the path in the unit's ExecStart, or fallback when there is no
// such unit, no systemd, or no readable --config in it. args are the command's
// arguments; when they set --config the answer is fallback without asking.
func Default(unit, fallback string, args []string) string {
	for _, a := range args {
		if a == "-config" || a == "--config" || strings.HasPrefix(a, "-config=") || strings.HasPrefix(a, "--config=") {
			return fallback
		}
	}
	out, err := show(unit)
	if err != nil {
		return fallback
	}
	if p := configFromExecStart(out); p != "" {
		return p
	}
	return fallback
}

// configFromExecStart reads the --config value from the output of
// systemctl show --property=ExecStart --value, which looks like
//
//	{ path=/usr/local/bin/latch ; argv[]=/usr/local/bin/latch serve --config /x/config.yaml ; ignore_errors=no ; ... }
//
// It returns "" unless the value is an absolute path without spaces.
func configFromExecStart(out string) string {
	_, rest, ok := strings.Cut(out, "argv[]=")
	if !ok {
		return ""
	}
	argv, _, _ := strings.Cut(rest, " ; ")
	fields := strings.Fields(argv)
	for i, f := range fields {
		var v string
		switch {
		case (f == "--config" || f == "-config") && i+1 < len(fields):
			v = fields[i+1]
		case strings.HasPrefix(f, "--config="):
			v = strings.TrimPrefix(f, "--config=")
		case strings.HasPrefix(f, "-config="):
			v = strings.TrimPrefix(f, "-config=")
		default:
			continue
		}
		if filepath.IsAbs(v) {
			return filepath.Clean(v)
		}
		return ""
	}
	return ""
}
