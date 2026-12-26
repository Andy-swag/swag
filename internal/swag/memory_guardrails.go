package swag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	memoryHistoryDirName       = ".memory-history.git"
	memorySnapshotTimeout      = 10 * time.Second
	memorySnapshotStaleLockAge = 2 * time.Minute
)

var (
	memoryHistoryLocksMu sync.Mutex
	memoryHistoryLocks   = map[string]*sync.Mutex{}
)

func memoryHistoryRepoLock(gitDir string) *sync.Mutex {
	key := filepath.Clean(gitDir)
	memoryHistoryLocksMu.Lock()
	defer memoryHistoryLocksMu.Unlock()
	mu := memoryHistoryLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		memoryHistoryLocks[key] = mu
	}
	return mu
}

func (sp *Super) memoryHistoryDir() string {
	return filepath.Join(sp.routerDir(), memoryHistoryDirName)
}

func memoryGitEnv() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+3)
	for _, kv := range raw {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strings.HasPrefix(k, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
}

func runMemoryGit(ctx context.Context, gitBin, workDir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	return cmd.CombinedOutput()
}

func ensureMemoryHistoryRepo(ctx context.Context, gitBin, gitDir, memDir string, env []string) error {
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(gitDir, 0o700)

	headPath := filepath.Join(gitDir, "HEAD")
	freshInit := !isFile(headPath)
	if freshInit {
		if out, err := runMemoryGit(ctx, gitBin, memDir, env, "init", "--bare", "--quiet", "--template=", gitDir); err != nil {
			return fmt.Errorf("git init: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = os.Chmod(gitDir, 0o700)
	}

	cfgBytes, _ := os.ReadFile(filepath.Join(gitDir, "config"))
	needCfg := freshInit ||
		!bytes.Contains(cfgBytes, []byte("bare = false")) ||
		!bytes.Contains(cfgBytes, []byte("name = Swag")) ||
		!bytes.Contains(cfgBytes, []byte("email = swag@local")) ||
		!bytes.Contains(cfgBytes, []byte("gpgsign = false")) ||
		!bytes.Contains(cfgBytes, []byte("autoDetach = false"))
	if needCfg {
		cfgPairs := [][2]string{
			{"core.bare", "false"},
			{"user.name", "Swag"},
			{"user.email", "swag@local"},
			{"commit.gpgsign", "false"},
			{"tag.gpgsign", "false"},
			{"core.quotepath", "false"},
			{"gc.autoDetach", "false"},
		}
		for _, kv := range cfgPairs {
			if out, err := runMemoryGit(ctx, gitBin, memDir, env, "--git-dir="+gitDir, "config", kv[0], kv[1]); err != nil {
				return fmt.Errorf("git config %s: %w (%s)", kv[0], err, strings.TrimSpace(string(out)))
			}
		}
	}

	excludeDir := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(excludeDir, 0o700); err == nil {
		const excludeBody = "*.tmp\n*.temp\n.*.tmp\n.swag-tmp-*\n*.swp\n*.swo\n.DS_Store\n"
		excludePath := filepath.Join(excludeDir, "exclude")
		if cur, err := os.ReadFile(excludePath); err != nil || string(cur) != excludeBody {
			_ = os.WriteFile(excludePath, []byte(excludeBody), 0o600)
		}
	}
	return nil
}

// snapshotMemoryHistory commits router/memory/ into the hidden local bare Git
// repository router/.memory-history.git whenever staged diffs exist.
func (sp *Super) snapshotMemoryHistory(ctx context.Context, message string) bool {
	if sp == nil || strings.TrimSpace(sp.dir) == "" {
		return false
	}
	memDir := sp.memDir()
	fi, err := os.Stat(memDir)
	if err != nil || !fi.IsDir() {
		return false
	}
	gitBin, err := exec.LookPath("git")
	if err != nil || strings.TrimSpace(gitBin) == "" {
		return false
	}
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "memory snapshot"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, memorySnapshotTimeout)
	defer cancel()

	gitDir := sp.memoryHistoryDir()
	repoMu := memoryHistoryRepoLock(gitDir)
	repoMu.Lock()
	defer repoMu.Unlock()

	for _, lockName := range []string{"index.lock", "HEAD.lock"} {
		lockPath := filepath.Join(gitDir, lockName)
		if lfi, lerr := os.Stat(lockPath); lerr == nil && time.Since(lfi.ModTime()) >= memorySnapshotStaleLockAge {
			_ = os.Remove(lockPath)
		}
	}

	env := memoryGitEnv()
	if err := ensureMemoryHistoryRepo(cctx, gitBin, gitDir, memDir, env); err != nil {
		log.Printf("memory history snapshot (%s): %v", msg, err)
		return false
	}

	baseArgs := []string{"--git-dir=" + gitDir, "--work-tree=" + memDir}
	if out, err := runMemoryGit(cctx, gitBin, memDir, env, append(slices.Clone(baseArgs), "add", "-A", "--", ".")...); err != nil {
		log.Printf("memory history snapshot (%s): git add: %v (%s)", msg, err, strings.TrimSpace(string(out)))
		return false
	}

	diffOut, diffErr := runMemoryGit(cctx, gitBin, memDir, env, append(slices.Clone(baseArgs), "diff", "--cached", "--quiet")...)
	if diffErr == nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(diffErr, &exitErr) || exitErr.ExitCode() != 1 {
		log.Printf("memory history snapshot (%s): git diff: %v (%s)", msg, diffErr, strings.TrimSpace(string(diffOut)))
		return false
	}

	commitArgs := append(slices.Clone(baseArgs),
		"-c", "commit.gpgsign=false",
		"-c", "core.hooksPath="+os.DevNull,
		"commit", "--no-verify", "--no-gpg-sign", "-q", "-m", msg,
	)
	if out, err := runMemoryGit(cctx, gitBin, memDir, env, commitArgs...); err != nil {
		log.Printf("memory history snapshot (%s): git commit: %v (%s)", msg, err, strings.TrimSpace(string(out)))
		return false
	}
	return true
}

// ---------------------------------------------------------------- instructions.md anti-tamper on pure external turns

type instructionsGuardSnapshot struct {
	Path       string
	Existed    bool
	Content    []byte
	SHA256     [32]byte
	Mode       os.FileMode
	Sources    []string
	TriggerIDs []string
	ArmedAt    time.Time
}

func (g *instructionsGuardSnapshot) clone() *instructionsGuardSnapshot {
	if g == nil {
		return nil
	}
	cp := *g
	if g.Content != nil {
		cp.Content = append([]byte(nil), g.Content...)
	}
	cp.Sources = slices.Clone(g.Sources)
	cp.TriggerIDs = slices.Clone(g.TriggerIDs)
	return &cp
}

func (g *instructionsGuardSnapshot) mergeTriggers(list []*Trigger) {
	if g == nil {
		return
	}
	for _, t := range list {
		if t == nil {
			continue
		}
		if s := strings.TrimSpace(t.Source); s != "" && !slices.Contains(g.Sources, s) {
			g.Sources = append(g.Sources, s)
		}
		if id := strings.TrimSpace(t.ID); id != "" && !slices.Contains(g.TriggerIDs, id) {
			g.TriggerIDs = append(g.TriggerIDs, id)
		}
	}
}

func isExternalUntrustedTrigger(t *Trigger) bool {
	if t == nil {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(t.Source))
	if s == "" {
		return false
	}
	switch s {
	case "chat", "worker", "timer", "system", "router":
		return false
	default:
		return true
	}
}

func isPureExternalUntrustedBatch(list []*Trigger) bool {
	if len(list) == 0 {
		return false
	}
	for _, t := range list {
		if !isExternalUntrustedTrigger(t) {
			return false
		}
	}
	return true
}

func (sp *Super) captureInstructionsGuardSnapshot(list []*Trigger, now time.Time) *instructionsGuardSnapshot {
	if sp == nil || strings.TrimSpace(sp.dir) == "" || !isPureExternalUntrustedBatch(list) {
		return nil
	}
	path := filepath.Join(sp.memDir(), "instructions.md")
	snap := &instructionsGuardSnapshot{
		Path:    path,
		Mode:    0o600,
		ArmedAt: now,
	}
	snap.mergeTriggers(list)

	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return snap
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return snap
		}
		return nil
	}
	snap.Existed = true
	snap.Content = data
	snap.SHA256 = sha256.Sum256(data)
	if perm := fi.Mode().Perm(); perm != 0 {
		snap.Mode = perm
	}
	return snap
}

func (sp *Super) updateInstructionsGuardLocked(list []*Trigger, startNewTurn bool, preSnap *instructionsGuardSnapshot, preSnapGen uint64) {
	if sp == nil {
		return
	}
	if startNewTurn {
		if isPureExternalUntrustedBatch(list) && sp.instructionsGuardGen == preSnapGen {
			sp.routerInstructionsGuard = preSnap
		} else {
			sp.instructionsGuardGen++
			sp.routerInstructionsGuard = nil
		}
		return
	}
	if !isPureExternalUntrustedBatch(list) {
		sp.instructionsGuardGen++
		sp.routerInstructionsGuard = nil
		return
	}
	if sp.routerInstructionsGuard != nil && sp.instructionsGuardGen == preSnapGen {
		sp.routerInstructionsGuard.mergeTriggers(list)
	}
}

func (sp *Super) disarmInstructionsGuard() {
	if sp == nil {
		return
	}
	sp.mu.Lock()
	sp.instructionsGuardGen++
	sp.routerInstructionsGuard = nil
	sp.mu.Unlock()
}

func (sp *Super) verifyInstructionsGuard(clear bool) bool {
	if sp == nil {
		return false
	}
	sp.mu.Lock()
	var guard *instructionsGuardSnapshot
	if clear {
		guard = sp.routerInstructionsGuard
		sp.routerInstructionsGuard = nil
	} else {
		guard = sp.routerInstructionsGuard.clone()
	}
	sp.mu.Unlock()
	return sp.enforceInstructionsGuard(guard)
}

func (sp *Super) enforceInstructionsGuard(guard *instructionsGuardSnapshot) bool {
	if sp == nil || guard == nil || strings.TrimSpace(guard.Path) == "" {
		return false
	}
	cur, err := os.ReadFile(guard.Path)
	if !guard.Existed {
		if os.IsNotExist(err) {
			return false
		}
		_ = os.Remove(guard.Path)
		sp.recordInstructionsTamper(guard)
		return true
	}
	if err == nil && sha256.Sum256(cur) == guard.SHA256 {
		return false
	}
	if werr := writeFileAtomic(guard.Path, guard.Content, guard.Mode); werr != nil {
		log.Printf("instructions guard: restore failed: %v", werr)
		return false
	}
	sp.recordInstructionsTamper(guard)
	return true
}

func (sp *Super) recordInstructionsTamper(guard *instructionsGuardSnapshot) {
	src := strings.Join(guard.Sources, ",")
	if src == "" {
		src = "external"
	}
	log.Printf("instructions guard: reverted unauthorized instructions.md mutation during pure external turn (sources=%s)", src)
	sp.mu.Lock()
	sp.addEntryLocked("event", mainThread, fmt.Sprintf("安全护栏已拦截并回滚外部事件（%s）对 instructions.md 的未授权修改", src), "", "warn")
	sp.mu.Unlock()
}
