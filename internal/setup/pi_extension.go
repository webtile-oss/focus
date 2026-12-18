package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/webtile-oss/focus/internal/brand"
)

const (
	piExtensionFileName        = brand.BinaryName + ".ts"
	piExtensionMarker          = "// Managed by " + brand.BinaryName + " setup."
	piExtensionMode            = fs.FileMode(0o644)
	piExtensionMaxBytes        = 256 << 10
	piExtensionDefaultRelDir   = ".pi/agent/extensions"
	piExtensionCustomEnvRelDir = "extensions"
)

// renderPiExtension generates the managed Pi TypeScript extension that captures baselines before
// edit/write calls (tool_call) and appends new diagnostics after edit/write calls (tool_result)
// while preserving event.structuredContent.
func renderPiExtension(command string) []byte {
	quoted := strconv.Quote(command)
	var b strings.Builder
	b.WriteString(piExtensionMarker + " Do not edit; remove with: " + brand.BinaryName + " setup --undo --harness pi\n")
	b.WriteString(`import { spawn } from "node:child_process";

const COMMAND = ` + quoted + `;
const EDIT_TOOLS = new Set(["edit", "write"]);
const MAX_OUTPUT_BYTES = 64 * 1024;

function runHook(phase: "pre" | "post", payload: Record<string, unknown>, timeoutMs: number): Promise<string | null> {
  return new Promise((resolve) => {
    let settled = false;
    const finish = (value: string | null) => {
      if (!settled) {
        settled = true;
        resolve(value);
      }
    };
    let child;
    try {
      child = spawn(COMMAND, ["hook", "--harness", "pi", "--phase", phase], {
        stdio: ["pipe", "pipe", "ignore"],
      });
    } catch {
      finish(null);
      return;
    }

    const chunks: Buffer[] = [];
    let total = 0;
    const timer = setTimeout(() => {
      try {
        child.kill("SIGKILL");
      } catch {
        // ignore
      }
      finish(null);
    }, timeoutMs);

    child.on("error", () => {
      clearTimeout(timer);
      finish(null);
    });

    child.stdout?.on("data", (chunk: Buffer) => {
      if (total < MAX_OUTPUT_BYTES) {
        const take = Math.min(chunk.length, MAX_OUTPUT_BYTES - total);
        chunks.push(chunk.subarray(0, take));
        total += take;
      }
    });

    child.on("close", (code) => {
      clearTimeout(timer);
      if (code !== 0 || phase !== "post" || total === 0) {
        finish(null);
        return;
      }
      try {
        const parsed = JSON.parse(Buffer.concat(chunks).toString("utf8"));
        const text = typeof parsed?.additionalContext === "string" ? parsed.additionalContext.trim() : "";
        finish(text || null);
      } catch {
        finish(null);
      }
    });

    try {
      child.stdin?.end(JSON.stringify(payload));
    } catch {
      clearTimeout(timer);
      finish(null);
    }
  });
}

function sessionIdOf(ctx: any): string {
  try {
    if (typeof ctx?.sessionManager?.getSessionId === "function") {
      const id = ctx.sessionManager.getSessionId();
      if (typeof id === "string") {
        return id;
      }
    }
  } catch {
    // ignore
  }
  return "";
}

export default function webtileFocusExtension(pi: any): void {
  // Capture baseline silently before edits; Pi's tool_call has no additionalContext channel.
  pi.on("tool_call", async (event: any, ctx: any) => {
    const toolName = String(event?.toolName ?? "").toLowerCase();
    if (!EDIT_TOOLS.has(toolName)) {
      return undefined;
    }
    await runHook(
      "pre",
      {
        tool_name: event.toolName,
        tool_input: event.input ?? {},
        cwd: typeof ctx?.cwd === "string" && ctx.cwd ? ctx.cwd : process.cwd(),
        session_id: sessionIdOf(ctx),
      },
      5000,
    );
    return undefined;
  });

  // Append newly introduced diagnostics on tool_result while preserving structuredContent.
  pi.on("tool_result", async (event: any, ctx: any) => {
    if (event?.isError) {
      return undefined;
    }
    const toolName = String(event?.toolName ?? "").toLowerCase();
    if (!EDIT_TOOLS.has(toolName)) {
      return undefined;
    }
    const extra = await runHook(
      "post",
      {
        tool_name: event.toolName,
        tool_input: event.input ?? {},
        cwd: typeof ctx?.cwd === "string" && ctx.cwd ? ctx.cwd : process.cwd(),
        session_id: sessionIdOf(ctx),
      },
      10000,
    );
    if (!extra) {
      return undefined;
    }
    const content = Array.isArray(event.content)
      ? [...event.content, { type: "text", text: extra }]
      : [{ type: "text", text: extra }];
    const update: Record<string, unknown> = { content };
    if (event.structuredContent !== undefined) {
      update.structuredContent = event.structuredContent;
    }
    return update;
  });
}
`)
	return []byte(b.String())
}

func isManagedPiExtension(data []byte) bool {
	return bytes.HasPrefix(data, []byte(piExtensionMarker))
}

type piExtTarget struct {
	base       string
	relDir     string
	path       string
	createBase bool
}

func (r setupRun) resolvePiExtensionTarget() (piExtTarget, string) {
	if custom := r.envConfigDir("PI_CODING_AGENT_DIR"); custom != "" {
		return piExtTarget{
			base:       custom,
			relDir:     piExtensionCustomEnvRelDir,
			path:       filepath.Join(custom, piExtensionCustomEnvRelDir, piExtensionFileName),
			createBase: true,
		}, ""
	}
	if r.env.Home == "" {
		return piExtTarget{}, "the home directory is unknown, so Pi's extensions folder cannot be found"
	}
	relDir := filepath.FromSlash(piExtensionDefaultRelDir)
	return piExtTarget{
		base:   r.env.Home,
		relDir: relDir,
		path:   filepath.Join(r.env.Home, relDir, piExtensionFileName),
	}, ""
}

func (r setupRun) planPiExtension(wire, skipped bool) setupPlan {
	p := setupPlan{label: harnessLabel("pi") + " hooks"}
	if wire && skipped {
		p.state = setupSkipped
		p.detail = "pi is not installed"
		return p
	}
	t, reason := r.resolvePiExtensionTarget()
	if reason != "" {
		p.state = setupSkipped
		p.detail = reason
		return p
	}

	file, err := readPiExtensionFile(t.base, t.relDir)
	if err != nil {
		return failedPlan(p, err.Error())
	}
	want := renderPiExtension(r.command)
	switch file.state {
	case skillForeign:
		p.state = setupSkipped
		p.detail = file.reason + ", not touched"
	case skillAbsent:
		if !wire {
			p.state = setupUnchanged
			p.detail = "not added, nothing to remove"
			return p
		}
		p.state, p.verb = setupChange, "add"
		p.detail = t.path
		p.steps = []setupStep{piExtWriteStep(t, want, "write")}
	case skillManaged:
		switch {
		case !wire:
			p.state, p.verb = setupChange, "remove"
			p.detail = t.path
			p.steps = []setupStep{piExtRemoveStep(t)}
		case bytes.Equal(file.data, want) && fileModeMatches(file.perm, piExtensionMode, runtime.GOOS):
			p.state = setupUnchanged
			p.detail = "already wired in " + t.path + ", not touched"
		default:
			p.state, p.verb = setupChange, "update"
			p.detail = t.path
			p.steps = []setupStep{piExtWriteStep(t, want, "rewrite")}
		}
	default:
		return failedPlan(p, fmt.Sprintf("unexpected extension state %d", file.state))
	}
	return p
}

func piExtDirSegments(relDir string) ([]string, error) {
	if relDir == "" || filepath.IsAbs(relDir) {
		return nil, fmt.Errorf("invalid extension directory %q", relDir)
	}
	raw := strings.Split(filepath.ToSlash(relDir), "/")
	segs := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("invalid extension directory %q", relDir)
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("invalid extension directory %q", relDir)
	}
	return segs, nil
}

func readPiExtensionFile(base, relDir string) (skillFile, error) {
	segs, err := piExtDirSegments(relDir)
	if err != nil {
		return skillFile{}, err
	}
	root, err := os.OpenRoot(base)
	if errors.Is(err, fs.ErrNotExist) {
		return skillFile{state: skillAbsent}, nil
	}
	if err != nil {
		return skillFile{}, fmt.Errorf("could not open %s: %w", base, err)
	}
	defer func() { _ = root.Close() }()
	return inspectPiExtInRoot(root, base, segs)
}

func inspectPiExtInRoot(root *os.Root, base string, dirSegments []string) (skillFile, error) {
	prefix := ""
	for _, seg := range dirSegments {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = filepath.Join(prefix, seg)
		}
		full := filepath.Join(base, prefix)
		info, err := root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return skillFile{state: skillAbsent}, nil
		case err != nil:
			return skillFile{}, fmt.Errorf("could not read %s: %w", full, err)
		case info.Mode()&os.ModeSymlink != 0:
			return skillFile{state: skillForeign, reason: full + " is a link"}, nil
		case !info.IsDir():
			return skillFile{state: skillForeign, reason: full + " is not a folder"}, nil
		}
	}

	extRel := filepath.Join(prefix, piExtensionFileName)
	fullExt := filepath.Join(base, extRel)
	info, err := root.Lstat(extRel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skillFile{state: skillAbsent}, nil
	case err != nil:
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullExt, err)
	case info.Mode()&os.ModeSymlink != 0:
		return skillFile{state: skillForeign, reason: fullExt + " is a link"}, nil
	case !info.Mode().IsRegular():
		return skillFile{state: skillForeign, reason: fullExt + " is not a file"}, nil
	}

	f, err := root.Open(extRel)
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullExt, err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullExt, err)
	}
	if !st.Mode().IsRegular() || !os.SameFile(info, st) {
		return skillFile{state: skillForeign, reason: fullExt + " changed while reading"}, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, piExtensionMaxBytes+1))
	if err != nil {
		return skillFile{}, fmt.Errorf("could not read %s: %w", fullExt, err)
	}
	if len(data) > piExtensionMaxBytes || !isManagedPiExtension(data) {
		return skillFile{state: skillForeign, reason: fullExt + " was not written by setup"}, nil
	}
	return skillFile{state: skillManaged, data: data, perm: st.Mode().Perm()}, nil
}

func piExtWriteStep(t piExtTarget, data []byte, verb string) setupStep {
	return setupStep{
		show: verb + " " + t.path,
		run: func(context.Context) error {
			segs, err := piExtDirSegments(t.relDir)
			if err != nil {
				return err
			}
			if t.createBase {
				if _, stErr := os.Lstat(t.base); errors.Is(stErr, fs.ErrNotExist) {
					if mkErr := os.MkdirAll(t.base, 0o700); mkErr != nil {
						return fmt.Errorf("could not create %s: %w", t.base, mkErr)
					}
				}
			}
			root, err := os.OpenRoot(t.base)
			if err != nil {
				return fmt.Errorf("could not open %s: %w", t.base, err)
			}
			defer func() { _ = root.Close() }()

			file, err := inspectPiExtInRoot(root, t.base, segs)
			if err != nil {
				return err
			}
			switch file.state {
			case skillAbsent, skillManaged:
				return writePiExtInRoot(root, t.base, segs, data)
			case skillForeign:
				return fmt.Errorf("not written: %s", file.reason)
			default:
				return fmt.Errorf("not written: unexpected extension state %d", file.state)
			}
		},
	}
}

func writePiExtInRoot(root *os.Root, base string, dirSegments []string, data []byte) error {
	prefix := ""
	for _, seg := range dirSegments {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = filepath.Join(prefix, seg)
		}
		full := filepath.Join(base, prefix)
		info, err := root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := root.Mkdir(prefix, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				return mkErr
			}
			info, err = root.Lstat(prefix)
			if err != nil {
				return fmt.Errorf("could not read %s: %w", full, err)
			}
		} else if err != nil {
			return fmt.Errorf("could not read %s: %w", full, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("not written: %s is a link", full)
		}
		if !info.IsDir() {
			return fmt.Errorf("not written: %s is not a folder", full)
		}
	}

	dirRel := prefix
	extRel := filepath.Join(dirRel, piExtensionFileName)
	fullExt := filepath.Join(base, extRel)
	if info, err := root.Lstat(extRel); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("not written: %s is a link", fullExt)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("not written: %s is not a file", fullExt)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not read %s: %w", fullExt, err)
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate temporary extension filename: %w", err)
	}
	tmpRel := filepath.Join(dirRel, "."+piExtensionFileName+"-"+hex.EncodeToString(rnd[:]))
	tmp, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(piExtensionMode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(tmpRel, extRel)
	}
	if err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

func piExtRemoveStep(t piExtTarget) setupStep {
	return setupStep{
		show: "delete " + t.path,
		run: func(context.Context) error {
			segs, err := piExtDirSegments(t.relDir)
			if err != nil {
				return err
			}
			root, err := os.OpenRoot(t.base)
			if errors.Is(err, fs.ErrNotExist) {
				return errNotAdded
			}
			if err != nil {
				return fmt.Errorf("could not open %s: %w", t.base, err)
			}
			defer func() { _ = root.Close() }()

			file, err := inspectPiExtInRoot(root, t.base, segs)
			if err != nil {
				return err
			}
			switch file.state {
			case skillAbsent:
				return errNotAdded
			case skillForeign:
				return fmt.Errorf("not deleted: %s", file.reason)
			case skillManaged:
				dirRel := filepath.Join(segs...)
				extRel := filepath.Join(dirRel, piExtensionFileName)
				if err := root.Remove(extRel); err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						return errNotAdded
					}
					return err
				}
				_ = root.Remove(dirRel)
				return nil
			default:
				return fmt.Errorf("not deleted: unexpected extension state %d", file.state)
			}
		},
	}
}
