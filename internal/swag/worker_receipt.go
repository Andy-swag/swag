package swag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const workerReceiptPath = "/api/node/worker-delivery"

type workerDeliveryKey struct {
	ID          string
	Worker      string
	PaneID      string
	WorkspaceID string
	Kind        string
	Session     string
	Instance    time.Time
	At          time.Time
	TriggerIDs  []string
	Digest      string
}

type workerPacket struct {
	Key    workerDeliveryKey
	Prompt string // empty means reconcile only
}

type workerReceipt struct {
	Binding   string
	Status    string
	At        time.Time
	Retryable bool
}

func workerDigest(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(text))))
}

func (k workerDeliveryKey) binding() string {
	b, _ := json.Marshal(k)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (k workerDeliveryKey) marker() string {
	return "[Swag delivery " + k.ID + "]\n"
}

func (s *Server) nodeWorkerDelivery(w http.ResponseWriter, r *http.Request) {
	var packet workerPacket
	if !decodeLimit(w, r, maxSyncBodyBytes, &packet) {
		return
	}
	if !s.node || s.nodeID == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "未绑定接收节点"})
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	receipt, err := s.receiveWorkerPacket(ctx, packet)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": "无法核对任务收据"})
		return
	}
	writeJSON(w, 200, receipt)
}

const workerReceiptTTL = 7 * 24 * time.Hour

var receiptPruneState = struct {
	sync.Mutex
	last time.Time
}{}

func pruneOldWorkerReceipts(dir string, now time.Time) {
	receiptPruneState.Lock()
	if !receiptPruneState.last.IsZero() && now.Sub(receiptPruneState.last) < time.Hour {
		receiptPruneState.Unlock()
		return
	}
	receiptPruneState.last = now
	receiptPruneState.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !ent.Type().IsRegular() {
			continue
		}
		info, err := ent.Info()
		if err != nil || now.Sub(info.ModTime()) <= workerReceiptTTL {
			continue
		}
		_ = os.Remove(filepath.Join(dir, ent.Name()))
	}
}

func (s *Server) receiptDir() string {
	if s.sup != nil {
		return filepath.Join(s.sup.dir, "worker-receipts")
	}
	return filepath.Join(swagDir(), "worker-receipts")
}

// A local file lock also excludes a submit that outlives its Hub connection.
// The first synced record fences this ID before any terminal IO. A probe that
// arrives before a delayed submit fences the ID too, without issuing a prompt.
func (s *Server) receiveWorkerPacket(ctx context.Context, p workerPacket) (workerReceipt, error) {
	k := p.Key
	pane, machine := split(k.PaneID)
	decoded, err := hex.DecodeString(k.ID)
	if err != nil || len(decoded) != 16 || machine != s.nodeID || strings.Contains(pane, "@") || !strings.Contains(pane, ":") ||
		(k.WorkspaceID != "" && machineOf(k.WorkspaceID) != machine) || (p.Prompt != "" && workerDigest(p.Prompt) != k.Digest) {
		return workerReceipt{}, errors.New("invalid delivery binding")
	}
	dir := s.receiptDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return workerReceipt{}, err
	}
	pruneOldWorkerReceipts(dir, time.Now())
	f, err := os.OpenFile(filepath.Join(dir, k.ID), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return workerReceipt{}, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return workerReceipt{}, err
	}
	buf, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return workerReceipt{}, err
	}
	key := k.binding()
	ack := workerReceipt{Binding: key, Status: "uncertain"}
	if len(buf) == 0 {
		if _, err = f.WriteString(key); err != nil {
			return workerReceipt{}, err
		}
		if err = f.Sync(); err != nil {
			return workerReceipt{}, err
		}
		d, err := os.Open(dir)
		if err != nil {
			return workerReceipt{}, err
		}
		err = d.Sync()
		d.Close()
		if err != nil {
			return workerReceipt{}, err
		}
	} else {
		if !strings.HasPrefix(string(buf), key) {
			return workerReceipt{}, errors.New("delivery id already bound")
		}
		var saved workerReceipt
		if json.Unmarshal(buf[len(key):], &saved) == nil && saved.Binding == key && (saved.Status == "received" || saved.Status == "rejected") {
			return saved, nil
		}
	}

	if len(buf) == 0 && p.Prompt != "" {
		if !s.workerAtPane(ctx, k, pane) {
			ack.Status = "rejected"
		} else {
			rejected, err := s.submitWorkerOnce(ctx, k, pane, k.marker()+strings.TrimSpace(p.Prompt))
			switch {
			case err == nil:
				ack.Status = "received"
			case rejected:
				ack.Status = "rejected"
			default:
				return ack, nil
			}
		}
	} else if s.workerTranscriptConfirms(ctx, k, pane) {
		ack.Status = "received"
	} else {
		ack.Retryable = s.workerAtPane(ctx, k, pane)
		return ack, nil
	}
	ack.At = time.Now().UTC()
	raw, err := json.Marshal(ack)
	if err != nil {
		return workerReceipt{}, err
	}
	if err = f.Truncate(int64(len(key))); err != nil {
		return workerReceipt{}, err
	}
	if _, err = f.WriteAt(raw, int64(len(key))); err != nil {
		return workerReceipt{}, err
	}
	if err = f.Sync(); err != nil {
		return workerReceipt{}, err
	}
	return ack, nil
}

func (s *Server) workerAtPane(ctx context.Context, k workerDeliveryKey, pane string) bool {
	if isPluginKind(k.Kind) {
		workspace, _ := split(k.WorkspaceID)
		var res struct {
			Pane Pane `json:"pane"`
		}
		return s.herdr.Call(ctx, "pane.get", map[string]any{"pane_id": pane}, &res) == nil && res.Pane.ID == pane && (workspace == "" || res.Pane.WorkspaceID == workspace)
	}
	var res struct {
		Agent Agent `json:"agent"`
	}
	if s.herdr.Call(ctx, "agent.get", map[string]any{"target": pane}, &res) != nil {
		return false
	}
	return k.matchesNativeAgent(res.Agent)
}

func (k workerDeliveryKey) matchesNativeAgent(a Agent) bool {
	pane, _ := split(k.PaneID)
	workspace, _ := split(k.WorkspaceID)
	if a.PaneID != pane || (workspace != "" && a.WorkspaceID != "" && a.WorkspaceID != workspace) ||
		(deref(a.Name) != "" && deref(a.Name) != k.Worker) || !sameAgentKind(deref(a.Agent), k.Kind) {
		return false
	}
	return k.Session == "" || (a.Session != nil && sessionID(a.Session.Kind, a.Session.Value) == k.Session) || (canonicalEngineKey(k.Kind) == "agy" && a.Session == nil)
}

func (s *Server) submitWorkerOnce(ctx context.Context, k workerDeliveryKey, pane, prompt string) (bool, error) {
	if isPluginKind(k.Kind) {
		if err := s.checkPluginPromptReady(ctx, pane); err != nil {
			return true, err
		}
		return false, s.herdr.sendBracketedPrompt(ctx, pane, prompt)
	}
	return s.herdr.submitOnce(ctx, pane, prompt, k.matchesNativeAgent)
}

// Screen text, assistant echoes and tool output cannot establish acceptance.
// Only the exact marked user input in this worker's transcript is evidence.
func (s *Server) workerTranscriptConfirms(ctx context.Context, k workerDeliveryKey, pane string) bool {
	if isPluginKind(k.Kind) {
		return false
	}
	kind := canonicalEngineKey(k.Kind)
	source, session := "id", k.Session
	if session == "" {
		var info struct {
			Agent Agent `json:"agent"`
		}
		if s.herdr.Call(ctx, "agent.get", map[string]any{"target": pane}, &info) != nil || !k.matchesNativeAgent(info.Agent) || info.Agent.Session == nil {
			return false
		}
		source, session = info.Agent.Session.Kind, info.Agent.Session.Value
	}
	path, format := s.findTranscript(kind, source, session, pane, "")
	// The chat viewer can show a best-effort agy match. A receipt cannot.
	if session == "" || path == "" || (kind == "agy" && source != "path" && filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path)))) != session) {
		return false
	}
	tr := newTranscript(path, format)
	tr.openTail()
	for _, m := range tr.msgs {
		if text, ok := strings.CutPrefix(strings.TrimSpace(m.Text), k.marker()); ok && m.Kind == "user" && workerDigest(text) == k.Digest {
			return true
		}
	}
	return false
}
