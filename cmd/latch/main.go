// Command latch securely lets AI agents monitor and manage servers without
// giving them unrestricted access. See README.md for the trust model.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/mhmdxsadk/latch/internal/admin"
	"github.com/mhmdxsadk/latch/internal/approval"
	"github.com/mhmdxsadk/latch/internal/audit"
	"github.com/mhmdxsadk/latch/internal/config"
	"github.com/mhmdxsadk/latch/internal/docker"
	"github.com/mhmdxsadk/latch/internal/excluded"
	"github.com/mhmdxsadk/latch/internal/files"
	"github.com/mhmdxsadk/latch/internal/host"
	"github.com/mhmdxsadk/latch/internal/mcp"
	"github.com/mhmdxsadk/latch/internal/netcheck"
	"github.com/mhmdxsadk/latch/internal/policy"
	"github.com/mhmdxsadk/latch/internal/ports"
	"github.com/mhmdxsadk/latch/internal/server"
	"github.com/mhmdxsadk/latch/internal/systemd"
	"github.com/mhmdxsadk/latch/internal/unitconfig"
)

// Set by GoReleaser via -ldflags.
var (
	version = "dev"
	commit  = "none"
)

// versionText is the output of "latch version": the version, then the commit
// and platform so a bug report can name the exact build.
func versionText(version, commit, goos, goarch string) string {
	detail := goos + "/" + goarch
	if commit != "" && commit != "none" {
		if len(commit) > 7 {
			commit = commit[:7]
		}
		detail = "commit " + commit + ", " + detail
	}
	return "latch " + version + "\n" + detail + "\n"
}

const usage = `Usage: latch <command> [flags]

Commands:
  serve      Start the Latch server
  validate   Validate configuration without starting the server
  doctor     Check that configured integrations are accessible
  pending    List changes waiting for approval
  approve    Approve a pending change: latch approve ID
  deny       Deny a pending change: latch deny ID
  requests   List recent changes and how they ended
  backups    List the backups Latch made of a file: latch backups PATH
  version    Print version information

Run "latch <command> -h" for command flags.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:], stderr)
	case "validate":
		return cmdValidate(args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(args[1:], stdout, stderr)
	case "pending":
		return cmdPending(args[1:], stdout, stderr)
	case "approve":
		return cmdDecide("approve", args[1:], stdout, stderr)
	case "deny":
		return cmdDecide("deny", args[1:], stdout, stderr)
	case "requests":
		return cmdRequests(args[1:], stdout, stderr)
	case "backups":
		return cmdBackups(args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprint(stdout, versionText(version, commit, runtime.GOOS, runtime.GOARCH))
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "latch: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// printConfigProblems prints one "latch: file[:line]: message" line per
// problem, the way compilers and tools like nginx -t and sshd -t do.
func printConfigProblems(w io.Writer, path string, err error) {
	for _, p := range config.Problems(err) {
		if p.Line > 0 {
			fmt.Fprintf(w, "latch: %s:%d: %s\n", path, p.Line, p.Text)
		} else {
			fmt.Fprintf(w, "latch: %s: %s\n", path, p.Text)
		}
	}
}

const defaultConfig = "/etc/latch/config.yaml"

// configFlag adds --config. Without it the commands read the file the latch
// service starts with (its unit's ExecStart), so a config that lives elsewhere
// needs no flag; /etc/latch/config.yaml when there is no such unit.
func configFlag(fs *flag.FlagSet, args []string) *string {
	return fs.String("config", unitconfig.Default("latch.service", defaultConfig, args), "path to the configuration file")
}

func cmdValidate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := configFlag(fs, args)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, err := config.Load(*path); err != nil {
		printConfigProblems(stderr, *path, err)
		return 1
	}
	fmt.Fprintf(stdout, "latch: %s: configuration OK\n", *path)
	return 0
}

// newFileGuard builds the block list for the file tools: the built-in rules,
// the config file itself, files.exclude and the home directories of the
// accounts in the socket group (the agents). If those homes cannot all be
// resolved, Latch still starts, with a warning, blocking the ones it found.
func newFileGuard(cfg *config.Config, configPath string, folders files.Folders, stderr io.Writer) (*files.Guard, error) {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return nil, fmt.Errorf("config path: %w", err)
	}
	homes, err := files.AgentHomes(cfg.Server.SocketGroup)
	if err != nil {
		fmt.Fprintf(stderr, "latch: warning: %v\n", err)
	}
	return files.NewGuard(files.DefaultRules(abs, homes, cfg.Files.Exclude), folders), nil
}

func cmdServe(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := configFlag(fs, args)
	stdio := fs.Bool("stdio", false, "serve a single client on stdin/stdout (development only; no privilege separation)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := config.Load(*path)
	if err != nil {
		printConfigProblems(stderr, *path, err)
		return 1
	}

	auditOut := stderr
	if cfg.Audit.File != "" {
		f, err := os.OpenFile(cfg.Audit.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // a path from the owner's config; the config location is the unit's own ExecStart
		if err != nil {
			fmt.Fprintf(stderr, "latch: open audit log: %v\n", err)
			return 1
		}
		defer f.Close()
		auditOut = f
	}
	al := audit.New(slog.New(slog.NewJSONHandler(auditOut, nil)))

	pol := policy.New(cfg)
	dk := docker.NewEngine(cfg.Docker.Socket)
	tracker := &excluded.Tracker{Docker: dk, Policy: pol, Ports: ports.Proc{}}
	prober := netcheck.New(pol, tracker, version)
	fileGuard, err := newFileGuard(cfg, *path, tracker, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "latch: %v\n", err)
		return 1
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "latch: warning: not running as root; changes and reads of protected files will fail")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Changes in progress are cancelled when Latch stops.
	lastID, err := approval.LoadLastID(approval.DefaultIDFile)
	if err != nil {
		fmt.Fprintf(stderr, "latch: %v\n", err)
		return 1
	}
	store := approval.New(approval.Options{Audit: al, Explain: mcp.ExplainActionError, Base: ctx,
		LastID: lastID, SaveID: approval.IDSaver(approval.DefaultIDFile)})
	go sweep(ctx, store)

	deps := &mcp.Deps{
		Policy:         pol,
		Host:           host.System{},
		Docker:         dk,
		Systemd:        systemd.NewBus(),
		Ports:          ports.Proc{},
		Files:          files.NewReader(fileGuard, files.DefaultLimits()),
		Net:            prober,
		HTTP:           prober,
		Editor:         files.NewEditor(fileGuard, files.NewBackups(files.DefaultBackupRoot)),
		Excluded:       tracker,
		Audit:          al,
		Version:        version,
		Actions:        store,
		DockerActions:  docker.NewActions(cfg.Docker.Socket),
		SystemdActions: systemd.NewActions(),
	}
	srv := mcp.NewServer(deps)

	if *stdio {
		fmt.Fprintln(stderr, "latch: WARNING: stdio mode has no privilege separation; use the Unix socket in production")
		if err := server.RunStdio(ctx, srv); err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "latch: %v\n", err)
			return 1
		}
		return 0
	}

	gid, err := server.GroupID(cfg.Server.SocketGroup)
	if err != nil {
		fmt.Fprintf(stderr, "latch: %v\n", err)
		return 1
	}
	ln, err := server.Listen(server.Options{Path: cfg.Server.Socket, Group: cfg.Server.SocketGroup})
	if err != nil {
		fmt.Fprintf(stderr, "latch: listen: %v\n", err)
		return 1
	}
	defer os.Remove(cfg.Server.Socket)
	adminLn, err := server.Listen(server.Options{Path: cfg.Server.AdminSocket, Admin: true})
	if err != nil {
		ln.Close()
		fmt.Fprintf(stderr, "latch: listen: %v\n", err)
		return 1
	}
	defer os.Remove(cfg.Server.AdminSocket)

	// Either server failing stops both.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	adminDone := make(chan error, 1)
	go func() {
		err := server.ServeAdmin(ctx, adminLn, admin.Handler(store), al)
		cancel()
		adminDone <- err
	}()
	fmt.Fprintf(stderr, "latch: listening on unix://%s (admin unix://%s)\n", cfg.Server.Socket, cfg.Server.AdminSocket)
	err = server.ServeUnix(ctx, ln, server.Handler(srv), gid, al)
	cancel()
	if aerr := <-adminDone; err == nil {
		err = aerr
	}
	if err != nil {
		fmt.Fprintf(stderr, "latch: %v\n", err)
		return 1
	}
	return 0
}

// sweep expires overdue requests every minute so expiry is audited on time.
func sweep(ctx context.Context, store *approval.Store) {
	// Often enough that an undo request runs within seconds of its time.
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			store.Sweep(ctx)
		}
	}
}
