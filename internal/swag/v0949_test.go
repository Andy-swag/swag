package swag

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAcquireHubLockExclusivity(t *testing.T) {
	dir := t.TempDir()
	l1, err := acquireHubLock(dir)
	if err != nil {
		t.Fatalf("first acquireHubLock failed: %v", err)
	}
	if _, err := acquireHubLock(dir); err == nil {
		l1.Close()
		t.Fatalf("second acquireHubLock should fail while lock is held")
	}
	l1.Close()
	l2, err := acquireHubLock(dir)
	if err != nil {
		t.Fatalf("acquireHubLock after release failed: %v", err)
	}
	l2.Close()
}

func TestTimerCheckCmdPreFilter(t *testing.T) {
	sp, _, call := newPendingTestEnv(t)

	// 1. Exit 0 + empty stdout -> silent skip (0 triggers created).
	tmSkip := &Timer{
		ID: "m10", Spec: "every 1h", Thread: mainThread, Text: "check queue",
		CheckCmd: "true", NextRun: time.Now().Add(-time.Minute), Enabled: true,
	}
	sp.mu.Lock()
	sp.st.Timers = append(sp.st.Timers, tmSkip)
	sp.fireTimerLocked(tmSkip, time.Now())
	sp.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sp.mu.Lock()
		runs := len(tmSkip.Runs)
		trigs := len(sp.st.Triggers)
		sp.mu.Unlock()
		if runs > 0 {
			if trigs != 0 {
				t.Fatalf("silent check-cmd should create 0 triggers, got %d", trigs)
			}
			if tmSkip.Runs[0].TriggerID != "" || !tmSkip.Runs[0].OK {
				t.Fatalf("silent check-cmd run should have empty TriggerID and OK=true, got %+v", tmSkip.Runs[0])
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(tmSkip.Runs) == 0 {
		t.Fatalf("timed out waiting for silent check-cmd run")
	}

	// 2. Non-empty stdout -> wakes router with [check-cmd output].
	tmWake := &Timer{
		ID: "m11", Spec: "every 1h", Thread: mainThread, Text: "alert check",
		CheckCmd: "printf 'ALERT: 3 jobs stalled'", NextRun: time.Now().Add(-time.Minute), Enabled: true,
	}
	sp.mu.Lock()
	sp.st.Timers = append(sp.st.Timers, tmWake)
	sp.fireTimerLocked(tmWake, time.Now())
	sp.mu.Unlock()

	deadline = time.Now().Add(3 * time.Second)
	var wokeText string
	for time.Now().Before(deadline) {
		sp.mu.Lock()
		if len(sp.st.Triggers) > 0 {
			wokeText = sp.st.Triggers[len(sp.st.Triggers)-1].Text
		}
		sp.mu.Unlock()
		if wokeText != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(wokeText, "[check-cmd output]") || !strings.Contains(wokeText, "ALERT: 3 jobs stalled") {
		t.Fatalf("expected wakeup trigger with check-cmd output, got %q", wokeText)
	}

	// 3. API accepts check_cmd with hub master token.
	rec := call("POST", "/api/super/timers", map[string]any{
		"spec": "every 2h", "text": "watch disk", "check_cmd": "true",
	})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"check_cmd":"true"`) {
		t.Fatalf("POST /api/super/timers with master token = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOneShotHibernateAndCancel(t *testing.T) {
	prevGrace := oneShotGrace
	oneShotGrace = 60 * time.Millisecond
	t.Cleanup(func() { oneShotGrace = prevGrace })

	sp, _, _ := newPendingTestEnv(t)

	// 1. Cancel before grace expires keeps worker alive.
	wKeep := &Worker{Name: "w-keep", Thread: mainThread, OneShot: true, Status: "idle", Session: "sess-keep"}
	sp.mu.Lock()
	sp.st.Workers[wKeep.Name] = wKeep
	sp.mu.Unlock()
	sp.scheduleOneShotHibernate(wKeep.Name)
	sp.cancelOneShotHibernate(wKeep.Name)
	time.Sleep(120 * time.Millisecond)
	sp.mu.Lock()
	endedKeep := wKeep.Ended
	sp.mu.Unlock()
	if endedKeep {
		t.Fatalf("cancelled oneshot worker should remain alive")
	}

	// 2. Uncancelled oneshot worker auto-hibernates after grace and keeps Session.
	wAuto := &Worker{Name: "w-auto", Thread: mainThread, OneShot: true, Status: "idle", Session: "sess-auto"}
	sp.mu.Lock()
	sp.st.Workers[wAuto.Name] = wAuto
	sp.mu.Unlock()
	sp.scheduleOneShotHibernate(wAuto.Name)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sp.mu.Lock()
		ended := wAuto.Ended
		sess := wAuto.Session
		sp.mu.Unlock()
		if ended {
			if sess != "sess-auto" {
				t.Fatalf("hibernated oneshot worker lost Session: got %q", sess)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("oneshot worker did not auto-hibernate after grace window")
}

func TestSessionStartInlinesUpFrontMemory(t *testing.T) {
	sp, _, _ := newPendingTestEnv(t)
	sp.ensureMemory()
	_ = os.WriteFile(filepath.Join(sp.memDir(), "instructions.md"), []byte("# Rules\n- Reuse warm workers.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(sp.memDir(), "notes", "index.md"), []byte("# Index\n- ops.md: core runbooks\n"), 0o600)
	_ = os.WriteFile(filepath.Join(sp.memDir(), "messages.md"), []byte("# Recent\n- 12-21 10:00 [chat:main] All checks green\n"), 0o600)

	got := sp.sessionStart()
	for _, want := range []string{"--- memory/instructions.md ---", "Reuse warm workers.", "--- memory/notes/index.md ---", "ops.md: core runbooks", "--- memory/messages.md ---", "All checks green"} {
		if !strings.Contains(got, want) {
			t.Fatalf("sessionStart() missing %q in:\n%s", want, got)
		}
	}
}

func TestDowngradeSemanticMarkupForFeishu(t *testing.T) {
	in := "检查结果：[!ok:已通过] 且 ==核心指标达标==；保留 `[!danger:原样代码]`。\n```\n[!warn:codeblock] ==raw==\n```"
	got := normalizeLarkMarkdown(in)
	if !strings.Contains(got, "**【已通过】**") || !strings.Contains(got, "**核心指标达标**") {
		t.Fatalf("expected semantic markup downgraded to bold, got:\n%s", got)
	}
	if !strings.Contains(got, "`[!danger:原样代码]`") || !strings.Contains(got, "[!warn:codeblock] ==raw==") {
		t.Fatalf("code spans/fences must not be altered, got:\n%s", got)
	}
}
