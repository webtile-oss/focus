package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/engine/workspace"
	"github.com/webtile-oss/focus/internal/ferr"
	"github.com/webtile-oss/focus/internal/harnesscan"
	"github.com/webtile-oss/focus/internal/lsp"
	"github.com/webtile-oss/focus/internal/setup"
	"github.com/webtile-oss/focus/internal/trust"
	"github.com/webtile-oss/focus/internal/version"
)

type doctorHost struct {
	goVersion        string
	goos             string
	goarch           string
	gomaxprocs       int
	getenv           func(string) string
	lookPath         func(string) (string, error)
	managedBinDir    func() (string, error)
	defaultTrustFile func() (string, error)
	setupEnv         func() setup.Env
	probeDaemon      func(ctx context.Context, settings daemonClientSettings) (*daemon.HealthResponse, string, error)
}

func defaultDoctorHost() doctorHost {
	return doctorHost{
		goVersion:        runtime.Version(),
		goos:             runtime.GOOS,
		goarch:           runtime.GOARCH,
		gomaxprocs:       runtime.GOMAXPROCS(0),
		getenv:           os.Getenv,
		lookPath:         lsp.LookPath,
		managedBinDir:    config.DefaultManagedBinDir,
		defaultTrustFile: defaultTrustFilePath,
		setupEnv:         setupEnvFactory,
		probeDaemon: func(ctx context.Context, settings daemonClientSettings) (*daemon.HealthResponse, string, error) {
			c, h, ep, err := probeDaemonDirect(ctx, settings, nil)
			if c != nil {
				c.Close()
			}
			return h, ep, err
		},
	}
}

type doctorRuntimeInfo struct {
	Version    string `json:"version"`
	Info       string `json:"info"`
	GoVersion  string `json:"goVersion"`
	GOOS       string `json:"goos"`
	GOARCH     string `json:"goarch"`
	GOMAXPROCS int    `json:"gomaxprocs"`
}

type doctorTrustInfo struct {
	Workspace    string   `json:"workspace"`
	TrustFile    string   `json:"trustFile"`
	Trusted      bool     `json:"trusted"`
	TrustedCount int      `json:"trustedCount"`
	Detected     []string `json:"detectedLanguages"`
	Error        string   `json:"error,omitempty"`
}

type doctorServerInfo struct {
	Language       string `json:"language"`
	Name           string `json:"name"`
	Detected       bool   `json:"detected"`
	Status         string `json:"status"` // "available", "untrusted-local", "missing"
	Binary         string `json:"binary,omitempty"`
	Source         string `json:"source,omitempty"`
	SettleStrategy string `json:"settleStrategy,omitempty"`
	Detail         string `json:"detail,omitempty"`
	Hint           string `json:"hint,omitempty"`
}

type doctorDaemonInfo struct {
	Running  bool   `json:"running"`
	Endpoint string `json:"endpoint,omitempty"`
	Version  string `json:"version,omitempty"`
	UptimeMs int64  `json:"uptimeMs,omitempty"`
	Detail   string `json:"detail"`
	Error    string `json:"error,omitempty"`
}

type doctorHarnessInfo struct {
	Name           string               `json:"name"`
	Label          string               `json:"label"`
	Installed      bool                 `json:"installed"`
	Connected      bool                 `json:"connected"`
	OtherScope     string               `json:"otherScope,omitempty"`
	Via            string               `json:"via,omitempty"`
	SkillInstalled bool                 `json:"skillInstalled"`
	Detail         string               `json:"detail"`
	Broken         bool                 `json:"broken,omitempty"`
	Findings       []harnesscan.Finding `json:"findings,omitempty"`
	Error          string               `json:"error,omitempty"`
}

type doctorReport struct {
	OK        bool                `json:"ok"`
	Runtime   doctorRuntimeInfo   `json:"runtime"`
	Trust     doctorTrustInfo     `json:"trust"`
	Servers   []doctorServerInfo  `json:"servers"`
	Daemon    doctorDaemonInfo    `json:"daemon"`
	Harnesses []doctorHarnessInfo `json:"harnesses"`
	Scan      *harnesscan.Result  `json:"scan,omitempty"`
}

// runDoctor implements "webtile-focus doctor [flags]".
func runDoctor(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()
	return executeDoctor(ctx, args, defaultDoctorHost(), stdout, stderr)
}

func executeDoctor(ctx context.Context, args []string, host doctorHost, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(brand.BinaryName+" doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "doctor [flags]", fs) }

	wsFlag := fs.String("workspace", "", "workspace root directory to inspect (defaults to cwd)")
	trustFileFlag := fs.String(flagTrustFile, "", "override workspace trust store file path")
	asJSON := fs.Bool("json", false, "print structured JSON report")
	clientFlags := bindDaemonClientFlags(fs, false)

	positional, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if len(positional) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: doctor takes no positional arguments\n", brand.BinaryName)
		return exitUsage
	}

	getenv := host.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	settings := clientFlags.resolve(fs, getenv)
	if err := settings.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		return exitUsage
	}

	report, failed := buildDoctorReport(ctx, host, strings.TrimSpace(*wsFlag), visitedFlags(fs)[flagTrustFile], strings.TrimSpace(*trustFileFlag), settings)
	if *asJSON {
		if err := writeJSON(stdout, report); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return exitFailure
		}
		if failed {
			return exitFailure
		}
		return exitOK
	}

	printDoctorText(stdout, report)
	if failed {
		return exitFailure
	}
	return exitOK
}

func buildDoctorReport(
	ctx context.Context,
	host doctorHost,
	wsInput string,
	trustExplicit bool,
	trustFlagVal string,
	settings daemonClientSettings,
) (doctorReport, bool) {
	failed := false
	report := doctorReport{
		OK: true,
		Runtime: doctorRuntimeInfo{
			Version:    version.Version,
			Info:       version.Info(),
			GoVersion:  host.goVersion,
			GOOS:       host.goos,
			GOARCH:     host.goarch,
			GOMAXPROCS: host.gomaxprocs,
		},
	}

	ws, wsErr := workspace.ResolveWorkspace(wsInput)
	if wsErr != nil {
		failed = true
		report.Trust.Workspace = wsInput
		report.Trust.Error = wsErr.Error()
		report.Trust.Detected = []string{}
	} else {
		report.Trust.Workspace = ws
		detected := lsp.DetectWorkspaceLanguages(ws)
		if detected == nil {
			detected = []string{}
		}
		report.Trust.Detected = detected
	}

	trustPath := ""
	switch {
	case trustExplicit && trustFlagVal != "":
		trustPath = trustFlagVal
	case !trustExplicit && strings.TrimSpace(host.getenv(envTrustFile)) != "":
		trustPath = strings.TrimSpace(host.getenv(envTrustFile))
	case host.defaultTrustFile != nil:
		if p, err := host.defaultTrustFile(); err == nil {
			trustPath = p
		}
	}
	report.Trust.TrustFile = trustPath

	store := trust.NewStore(trustPath)
	if trustPath != "" {
		entries, listErr := store.List()
		if listErr != nil {
			failed = true
			if report.Trust.Error == "" {
				report.Trust.Error = listErr.Error()
			}
		} else {
			report.Trust.TrustedCount = len(entries)
		}
		if wsErr == nil {
			trusted, trustErr := store.IsTrusted(ws)
			if trustErr != nil {
				failed = true
				if report.Trust.Error == "" {
					report.Trust.Error = trustErr.Error()
				}
			} else {
				report.Trust.Trusted = trusted
			}
		}
	}

	managedDir := ""
	if host.managedBinDir != nil {
		if dir, err := host.managedBinDir(); err == nil {
			managedDir = dir
		}
	}

	specs := lsp.DefaultRegistry()
	report.Servers = make([]doctorServerInfo, 0, len(specs))
	for _, spec := range specs {
		detected := slices.Contains(report.Trust.Detected, spec.Language)
		resolved, resErr := lsp.ResolveBinary(ctx, spec, ws, report.Trust.Trusted, managedDir, host.lookPath)
		info := doctorServerInfo{
			Language:       spec.Language,
			Name:           spec.Name,
			Detected:       detected,
			SettleStrategy: string(spec.Settle),
		}
		if resErr == nil {
			info.Status = "available"
			info.Name = resolved.Name
			info.Binary = resolved.Binary
			info.Source = string(resolved.Source)
			info.SettleStrategy = string(resolved.Settle)
			info.Detail = fmt.Sprintf("%s (%s)", resolved.Binary, resolved.Source)
		} else {
			if code, ok := ferr.CodeOf(resErr); ok && code == ferr.CodeWorkspaceUntrusted {
				info.Status = "untrusted-local"
			} else {
				info.Status = "missing"
			}
			info.Detail = resErr.Error()
			if detected {
				// A language present in the workspace without a usable server means diagnostics for it can only
				// be "unknown": that is a failed health check, not an OK one.
				failed = true
				info.Hint = serverInstallHint(spec.Language)
			}
		}
		report.Servers = append(report.Servers, info)
	}

	if host.probeDaemon != nil {
		health, ep, dErr := host.probeDaemon(ctx, settings)
		switch {
		case dErr == nil && health != nil:
			report.Daemon = doctorDaemonInfo{
				Running:  true,
				Endpoint: ep,
				Version:  health.Version,
				UptimeMs: health.UptimeMs,
				Detail:   fmt.Sprintf("running at %s (version %s, uptime %s)", ep, health.Version, (time.Duration(health.UptimeMs) * time.Millisecond).Truncate(time.Second)),
			}
		case errors.Is(dErr, daemon.ErrDaemonUnreachable):
			report.Daemon = doctorDaemonInfo{
				Running:  false,
				Endpoint: ep,
				Detail:   "not running (" + brand.BinaryName + " mcp starts one on demand)",
			}
		case dErr == nil:
			report.Daemon = doctorDaemonInfo{
				Running:  false,
				Endpoint: ep,
				Detail:   "probe failed: empty health response",
				Error:    "empty health response",
			}
		default:
			report.Daemon = doctorDaemonInfo{
				Running:  false,
				Endpoint: ep,
				Detail:   "probe failed: " + dErr.Error(),
				Error:    dErr.Error(),
			}
		}
	}

	if host.setupEnv != nil {
		scan, statuses := setup.InspectHarnesses(host.setupEnv())
		report.Scan = &scan
		report.Harnesses = make([]doctorHarnessInfo, 0, len(statuses))
		for _, st := range statuses {
			hi := doctorHarnessInfo{
				Name:           st.Name,
				Label:          st.Label,
				Installed:      st.Installed,
				Connected:      st.Connected,
				OtherScope:     st.OtherScope,
				Via:            st.Via,
				SkillInstalled: st.SkillInstalled,
				Detail:         st.Detail,
				Broken:         st.Broken,
				Findings:       st.Findings,
			}
			if st.Err != nil {
				hi.Error = st.Err.Error()
			}
			if st.Broken {
				failed = true
			}
			report.Harnesses = append(report.Harnesses, hi)
		}
	} else {
		report.Harnesses = []doctorHarnessInfo{}
	}

	report.OK = !failed
	return report, failed
}

// serverInstallHint says how to install the language server for a workspace language that has none usable.
func serverInstallHint(language string) string {
	switch language {
	case "go":
		return "install gopls (go install golang.org/x/tools/gopls@latest) and make sure `go` is on PATH"
	case "typescript":
		return "install TypeScript 7 or newer (npm install -D typescript) or typescript-language-server"
	case "python":
		return "install basedpyright or pyright (pip install basedpyright)"
	case "rust":
		return "install rust-analyzer (rustup component add rust-analyzer)"
	case "c":
		return "install clangd (LLVM or your platform's clang tools)"
	default:
		return ""
	}
}

func printDoctorText(w io.Writer, r doctorReport) {
	_, _ = fmt.Fprintf(w, "OK runtime: %s (GOMAXPROCS=%d)\n", r.Runtime.Info, r.Runtime.GOMAXPROCS)

	if r.Trust.Error != "" {
		_, _ = fmt.Fprintf(w, "FAIL workspace/trust: %s\n", r.Trust.Error)
	} else {
		trustState := "untrusted"
		if r.Trust.Trusted {
			trustState = "trusted"
		}
		langs := "none detected"
		if len(r.Trust.Detected) > 0 {
			langs = strings.Join(r.Trust.Detected, ", ")
		}
		_, _ = fmt.Fprintf(w, "OK workspace: %s (%s; languages: %s; store: %s, %d trusted)\n",
			r.Trust.Workspace, trustState, langs, r.Trust.TrustFile, r.Trust.TrustedCount)
	}

	for _, srv := range r.Servers {
		tag := "OK"
		if srv.Status != "available" && srv.Detected {
			tag = "FAIL"
		}
		marker := ""
		if srv.Detected {
			marker = " [workspace]"
		}
		_, _ = fmt.Fprintf(w, "%s lsp/%s%s: %s — %s\n", tag, srv.Language, marker, srv.Status, srv.Detail)
		if srv.Hint != "" {
			_, _ = fmt.Fprintf(w, "     hint: %s\n", srv.Hint)
		}
	}

	daemonTag := "OK"
	if r.Daemon.Error != "" {
		daemonTag = "WARN"
	}
	_, _ = fmt.Fprintf(w, "%s daemon: %s\n", daemonTag, r.Daemon.Detail)

	for _, h := range r.Harnesses {
		tag := "OK"
		switch {
		case h.Broken:
			tag = "FAIL"
		case h.Error != "":
			tag = "WARN"
		}
		skillNote := ""
		if h.Installed {
			if h.SkillInstalled {
				skillNote = ", skill installed"
			} else {
				skillNote = ", skill not installed"
			}
		}
		_, _ = fmt.Fprintf(w, "%s harness/%s: %s%s\n", tag, h.Name, h.Detail, skillNote)
		for _, f := range h.Findings {
			findingTag := "WARN"
			if f.Severity == harnesscan.SeverityError {
				findingTag = "FAIL"
			}
			_, _ = fmt.Fprintf(w, "%s harness/%s: %s\n", findingTag, h.Name, f.Message)
		}
	}
}
