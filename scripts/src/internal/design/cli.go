package design

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// RunCLI executes the `gentle-odd design` CLI subcommands (`mcp`, `serve`, `list`, `status`).
func RunCLI(args []string, version string) error {
	return runCLIWithIO(args, version, os.Stdin, os.Stdout, os.Stderr)
}

func runCLIWithIO(args []string, version string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		printDesignUsage(out)
		return nil
	}

	switch args[0] {
	case "-h", "--help", "help":
		printDesignUsage(out)
		return nil
	case "mcp":
		return runMCPCLIWithIO(nil, args[1:], version, in, out, errOut)
	case "serve":
		return runServeCLIWithIO(nil, args[1:], out, errOut)
	case "list":
		return runListCLIWithWriter(args[1:], out, errOut)
	case "status":
		return runStatusCLIWithWriter(args[1:], out, errOut)
	default:
		return fmt.Errorf("unknown design subcommand %q (expected mcp, serve, list, or status)", args[0])
	}
}

func printDesignUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `gentle-odd design — Gentle Design MCP server & local Canvas Studio

Usage:
  gentle-odd design mcp [--cwd <dir>]
  gentle-odd design serve [--cwd <dir>] [--slug <slug>] [--port <n>] [--no-open] [slug]
  gentle-odd design list [--cwd <dir>] [--json]
  gentle-odd design status [--cwd <dir>]`)
}

func parseFlagSet(fs *flag.FlagSet, args []string) (bool, error) {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return true, nil
	}
	return false, err
}

func runMCPCLIWithIO(ctx context.Context, args []string, version string, in io.Reader, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("design mcp", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var cwd string
	fs.StringVar(&cwd, "cwd", "", "Default workspace directory")
	if helped, err := parseFlagSet(fs, args); helped || err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("design mcp takes no positional arguments (got %q)", fs.Arg(0))
	}
	cwdExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cwd" {
			cwdExplicit = true
		}
	})
	resolvedCwd, err := resolveWorkspaceCwd(cwd, "")
	if err != nil {
		return err
	}

	if ctx == nil {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	if cwdExplicit {
		svc := NewServiceWithOptions(ServiceOptions{
			PinnedCwd:    resolvedCwd,
			PinWorkspace: true,
		})
		return ServeMCPWithService(ctx, in, out, svc, resolvedCwd, version)
	}
	return ServeMCP(ctx, in, out, resolvedCwd, version)
}

func runServeCLIWithIO(ctx context.Context, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("design serve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var (
		cwd    string
		slug   string
		port   int
		noOpen bool
	)
	fs.StringVar(&cwd, "cwd", "", "Workspace directory")
	fs.StringVar(&slug, "slug", "", "Design slug to show on the canvas")
	fs.IntVar(&port, "port", 0, "Loopback TCP port (0 for ephemeral)")
	fs.BoolVar(&noOpen, "no-open", false, "Do not open the system browser")
	if helped, err := parseFlagSet(fs, args); helped || err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("design serve accepts at most one positional slug (got %d)", fs.NArg())
	}
	if fs.NArg() == 1 {
		if slug != "" {
			return errors.New("specify slug either via --slug or as a positional argument, not both")
		}
		slug = fs.Arg(0)
	}
	if port < 0 || port > 65535 {
		return fmt.Errorf("port %d must be between 0 and 65535", port)
	}

	resolvedCwd, err := resolveWorkspaceCwd(cwd, "")
	if err != nil {
		return err
	}
	designRoot := filepath.Join(resolvedCwd, "design")
	targetSlug, err := resolveOpenSlug(designRoot, slug)
	if err != nil {
		return err
	}

	srv, err := NewServer(ServerOptions{
		DesignRoot:  designRoot,
		ListenAddr:  fmt.Sprintf("127.0.0.1:%d", port),
		InitialSlug: targetSlug,
	})
	if err != nil {
		return err
	}

	if ctx == nil {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
	}

	if err := srv.Start(ctx); err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()

	canvasURL := srv.URL(targetSlug)
	_, _ = fmt.Fprintf(out, "Design canvas: %s\n", canvasURL)

	if !noOpen && os.Getenv("GENTLE_DESIGN_OPEN_BROWSER") != "0" {
		opened, berr := OpenBrowser(canvasURL)
		if !opened {
			if berr != nil {
				_, _ = fmt.Fprintf(errOut, "The browser could not be opened (%v). Open the URL manually.\n", berr)
			} else {
				_, _ = fmt.Fprintln(errOut, "The browser could not be opened. Open the URL manually.")
			}
		}
	}

	<-ctx.Done()
	return nil
}

func runListCLIWithWriter(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("design list", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var (
		cwd      string
		jsonMode bool
	)
	fs.StringVar(&cwd, "cwd", "", "Workspace directory")
	fs.BoolVar(&jsonMode, "json", false, "Output JSON details")
	if helped, err := parseFlagSet(fs, args); helped || err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("design list takes no positional arguments (got %q)", fs.Arg(0))
	}

	svc := NewService()
	res, err := svc.RunDesignTool(context.Background(), cwd, DesignToolParams{Action: "list"})
	if err != nil {
		return err
	}
	if jsonMode {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Details)
	}
	_, _ = fmt.Fprintln(out, strings.Join(res.Texts, "\n"))
	return nil
}

func runStatusCLIWithWriter(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("design status", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var cwd string
	fs.StringVar(&cwd, "cwd", "", "Workspace directory")
	if helped, err := parseFlagSet(fs, args); helped || err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("design status takes no positional arguments (got %q)", fs.Arg(0))
	}

	resolvedCwd, err := resolveWorkspaceCwd(cwd, "")
	if err != nil {
		return err
	}
	designRoot := filepath.Join(resolvedCwd, "design")
	designs, err := ListDesigns(designRoot)
	if err != nil {
		return err
	}
	_, hasSysBoard := resolveSystemBoard(designRoot)
	sourcesRes, err := DetectDesignSources(resolvedCwd, designRoot)
	if err != nil {
		return err
	}
	openComments, problems, err := NewCommentStore(designRoot).ListAllOpenReport()
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(out, "Workspace: %s\n", resolvedCwd)
	_, _ = fmt.Fprintf(out, "Design dir: %s\n", designRoot)
	_, _ = fmt.Fprintf(out, "Designs: %d\n", len(designs))
	if hasSysBoard {
		_, _ = fmt.Fprintln(out, "System board: design/system.html (present)")
	} else {
		_, _ = fmt.Fprintln(out, "System board: missing")
	}
	if !sourcesRes.SystemExists {
		_, _ = fmt.Fprintf(out, "System tokens: design/system.md missing (%d source(s) detected)\n", len(sourcesRes.Sources))
	} else if len(sourcesRes.StaleSources) > 0 {
		_, _ = fmt.Fprintf(out, "System tokens: design/system.md stale (%d source(s) newer)\n", len(sourcesRes.StaleSources))
	} else {
		_, _ = fmt.Fprintf(out, "System tokens: design/system.md up to date (%d source(s))\n", len(sourcesRes.Sources))
	}
	_, _ = fmt.Fprintf(out, "Open comments: %d\n", len(openComments))
	for _, p := range problems {
		_, _ = fmt.Fprintf(out, "Warning: %s\n", p)
	}
	return nil
}
