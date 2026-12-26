package swag

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	peerLinkDirect     = "direct"
	peerLinkPullServer = "pull_server"
	peerLinkPullClient = "pull_client"

	peerOutboxTTL             = 7 * 24 * time.Hour
	peerOutboxMaxPerPeer      = 64
	peerOutboxMaxBytesPerPeer = 4 << 20
	peerOutboxMaxGlobal       = 512
	peerOutboxMaxBytesGlobal  = 32 << 20
	peerOutboxBatchLimit      = 10
	peerPollDefaultWaitSec    = 25
	peerPollMaxWaitSec        = 30
	peerPollAckMaxIDs         = 64
	peerPollOnlineWindow      = 40 * time.Second
	peerPollLastOKFlushEvery  = 60 * time.Second
	peerPairAcceptRatePerMin  = 10.0
	peerPairAcceptBurst       = 10.0
	peerPollClientTimeout     = 35 * time.Second
	peerPollMaxRespBytes      = 2 << 20
	peerPollRetry429Delay     = 15 * time.Second
	peerPollPausedDelay       = 45 * time.Second
)

var errPeerOutboxFull = errors.New("peer outbox full")

type PeerOutboxEvent struct {
	Seq       int64           `json:"-"`
	ID        string          `json:"id"`
	Type      string          `json:"type"` // activate | inbox | card | revoke
	Payload   json.RawMessage `json:"payload"`
	CreatedAt int64           `json:"created_at"`
}

type peerPollResp struct {
	Events  []PeerOutboxEvent `json:"events"`
	HasMore bool              `json:"has_more"`
}

type pollWakeKind int

const (
	pollWakeEvent pollWakeKind = iota + 1
	pollWakeRevoke
)

type pollWakeSignal struct {
	kind   pollWakeKind
	reason string
}

type pollWaiter struct {
	ch       chan pollWakeSignal
	replaced chan struct{}
	closed   bool
}

func (w *pollWaiter) closeReplacedLocked() {
	if w != nil && !w.closed {
		w.closed = true
		close(w.replaced)
	}
}

type peerPoller struct {
	peerID string
	cancel context.CancelFunc
}

func normalizePeerLinkMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case peerLinkPullServer:
		return peerLinkPullServer
	case peerLinkPullClient:
		return peerLinkPullClient
	default:
		return peerLinkDirect
	}
}

func hasNonLoopbackAddr(addrs []string) bool {
	for _, a := range addrs {
		if classifyPeerAddr(a) != peerAddrLoopback {
			return true
		}
	}
	return false
}

func newPeerOutboxID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "po_" + hex.EncodeToString(b)
}

func jitterPeerDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	frac := float64(binary.LittleEndian.Uint64(b[:])%10000) / 10000.0
	return time.Duration(float64(base) * (0.8 + 0.4*frac))
}

func (pm *PeerManager) allowPairAccept(now time.Time) bool {
	if pm == nil {
		return true
	}
	pm.mu.Lock()
	b := pm.pairAcceptBucket
	pm.mu.Unlock()
	return b == nil || b.allow(now)
}

func (pm *PeerManager) countPendingIncoming() int {
	if pm == nil || pm.db == nil {
		return 0
	}
	var n int
	_ = pm.db.QueryRow(`SELECT COUNT(*) FROM peers WHERE status = 'pending_incoming'`).Scan(&n)
	return n
}

func (pm *PeerManager) wakePollWaiter(peerID string, sig pollWakeSignal) {
	if pm == nil || peerID == "" {
		return
	}
	pm.mu.Lock()
	if w := pm.pollWaiters[peerID]; w != nil {
		select {
		case w.ch <- sig:
		default:
		}
	}
	pm.mu.Unlock()
}

func (pm *PeerManager) closePollWaiter(peerID string) {
	if pm == nil || peerID == "" {
		return
	}
	pm.mu.Lock()
	if w := pm.pollWaiters[peerID]; w != nil {
		w.closeReplacedLocked()
		delete(pm.pollWaiters, peerID)
	}
	pm.mu.Unlock()
}

func (pm *PeerManager) isPullOnlineLocked(peerID string, now time.Time) bool {
	if pm.pollWaiters[peerID] != nil {
		return true
	}
	win := pm.pollOnlineWindow
	if win <= 0 {
		win = peerPollOnlineWindow
	}
	if t, ok := pm.lastPollAt[peerID]; ok && !t.IsZero() {
		delta := now.Sub(t)
		if delta >= -win && delta <= win {
			return true
		}
	}
	return pm.clientPollOnline[peerID]
}

func (pm *PeerManager) isPullOnline(peerID string) bool {
	if pm == nil || peerID == "" {
		return false
	}
	now := pm.now()
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.isPullOnlineLocked(peerID, now)
}

func (pm *PeerManager) pollWaitSeconds() int {
	pm.mu.Lock()
	w := pm.pollWaitSec
	pm.mu.Unlock()
	if w <= 0 {
		return peerPollDefaultWaitSec
	}
	if w > peerPollMaxWaitSec {
		return peerPollMaxWaitSec
	}
	return w
}

func (pm *PeerManager) pollRetry429Duration() time.Duration {
	pm.mu.Lock()
	d := pm.pollRetry429
	pm.mu.Unlock()
	if d > 0 {
		return d
	}
	return peerPollRetry429Delay
}

func (pm *PeerManager) pollPausedDuration() time.Duration {
	pm.mu.Lock()
	d := pm.pollPausedInterval
	pm.mu.Unlock()
	if d > 0 {
		return d
	}
	return peerPollPausedDelay
}

func (pm *PeerManager) pollBackoffBaseDuration() time.Duration {
	pm.mu.Lock()
	d := pm.pollBackoffBase
	pm.mu.Unlock()
	if d > 0 {
		return d
	}
	return time.Second
}

// ---------------------------------------------------------------- outbox persistence

func pruneExpiredOutboxTx(tx *sql.Tx, nowUnix int64) (int, error) {
	rows, err := tx.Query(`SELECT DISTINCT msg_id FROM peer_outbox WHERE expires_at <= ? AND msg_id != ''`, nowUnix)
	if err != nil {
		return 0, err
	}
	var expired []string
	for rows.Next() {
		var mid string
		if rows.Scan(&mid) == nil && mid != "" {
			expired = append(expired, mid)
		}
	}
	rows.Close()
	for _, mid := range expired {
		_, _ = tx.Exec(`UPDATE peer_messages SET status = 'expired' WHERE msg_id = ? AND status = 'queued'`, mid)
	}
	res, err := tx.Exec(`DELETE FROM peer_outbox WHERE expires_at <= ?`, nowUnix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (pm *PeerManager) pruneExpiredOutbox() int {
	if pm == nil || pm.db == nil {
		return 0
	}
	tx, err := pm.db.Begin()
	if err != nil {
		return 0
	}
	defer tx.Rollback()
	n, err := pruneExpiredOutboxTx(tx, pm.now().Unix())
	if err != nil || n == 0 {
		return 0
	}
	if err := tx.Commit(); err != nil {
		return 0
	}
	return n
}

func checkOutboxQuotaTx(tx *sql.Tx, peerID string, addBytes int64) error {
	if addBytes > peerMaxReqBytes {
		return fmt.Errorf("事件载荷超过 256 KB 限制")
	}
	var peerCount int
	var peerBytes int64
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(payload AS BLOB))), 0) FROM peer_outbox WHERE peer_id = ?`, peerID).
		Scan(&peerCount, &peerBytes); err != nil {
		return err
	}
	if peerCount >= peerOutboxMaxPerPeer || peerBytes+addBytes > peerOutboxMaxBytesPerPeer {
		return fmt.Errorf("%w: 该好友暂存信箱已满（上限 %d 条）", errPeerOutboxFull, peerOutboxMaxPerPeer)
	}
	var globalCount int
	var globalBytes int64
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(payload AS BLOB))), 0) FROM peer_outbox`).
		Scan(&globalCount, &globalBytes); err != nil {
		return err
	}
	if globalCount >= peerOutboxMaxGlobal || globalBytes+addBytes > peerOutboxMaxBytesGlobal {
		return fmt.Errorf("%w: 本机暂存信箱总量已达上限", errPeerOutboxFull)
	}
	return nil
}

func (pm *PeerManager) enqueueOutboxInbox(peerID, msgID string, payload []byte, msg PeerMessage) error {
	now := pm.now()
	nowUnix := now.Unix()
	expUnix := now.Add(peerOutboxTTL).Unix()
	ts := msg.CreatedAt.Unix()
	if msg.CreatedAt.IsZero() {
		ts = nowUnix
	}
	tx, err := pm.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := pruneExpiredOutboxTx(tx, nowUnix); err != nil {
		return err
	}
	if err := checkOutboxQuotaTx(tx, peerID, int64(len(payload))); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO peer_outbox(id, peer_id, event_type, msg_id, payload, created_at, expires_at) VALUES(?,?,?,?,?,?,?)`,
		newPeerOutboxID(), peerID, "inbox", msgID, string(payload), nowUnix, expUnix); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO peer_messages(msg_id, peer_id, topic_id, thread, direction, kind, subject, body, in_reply_to, trigger_id, entry_id, status, hop, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.MsgID, msg.PeerID, msg.TopicID, msg.Thread, msg.Direction, msg.Kind, msg.Subject, msg.Body,
		msg.InReplyTo, msg.TriggerID, msg.EntryID, msg.Status, msg.Hop, ts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	pm.wakePollWaiter(peerID, pollWakeSignal{kind: pollWakeEvent})
	return nil
}

func (pm *PeerManager) ackOutboxEvents(peerID string, ids []string) (int, error) {
	if pm == nil || pm.db == nil || len(ids) == 0 {
		return 0, nil
	}
	tx, err := pm.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	acked := 0
	for _, id := range ids {
		var msgID string
		err := tx.QueryRow(`SELECT msg_id FROM peer_outbox WHERE peer_id = ? AND id = ?`, peerID, id).Scan(&msgID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		res, err := tx.Exec(`DELETE FROM peer_outbox WHERE peer_id = ? AND id = ?`, peerID, id)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			acked++
			if msgID != "" {
				_, _ = tx.Exec(`UPDATE peer_messages SET status = 'delivered' WHERE msg_id = ? AND peer_id = ? AND status = 'queued'`, msgID, peerID)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return acked, nil
}

func (pm *PeerManager) fetchOutboxBatch(peerID string, limit int) ([]PeerOutboxEvent, bool, error) {
	if limit <= 0 {
		limit = peerOutboxBatchLimit
	}
	pm.pruneExpiredOutbox()
	nowUnix := pm.now().Unix()
	rows, err := pm.db.Query(`SELECT seq, id, event_type, payload, created_at FROM peer_outbox WHERE peer_id = ? AND expires_at > ? ORDER BY seq ASC LIMIT ?`,
		peerID, nowUnix, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]PeerOutboxEvent, 0, limit)
	hasMore := false
	for rows.Next() {
		var ev PeerOutboxEvent
		var rawPayload string
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &rawPayload, &ev.CreatedAt); err != nil {
			return nil, false, err
		}
		if len(out) >= limit {
			hasMore = true
			break
		}
		if json.Valid([]byte(rawPayload)) {
			ev.Payload = json.RawMessage(rawPayload)
		} else {
			ev.Payload = json.RawMessage(`{}`)
		}
		out = append(out, ev)
	}
	return out, hasMore, rows.Err()
}

func (pm *PeerManager) outboxCountsByPeer() map[string]int {
	out := map[string]int{}
	if pm == nil || pm.db == nil {
		return out
	}
	pm.pruneExpiredOutbox()
	rows, err := pm.db.Query(`SELECT peer_id, COUNT(*) FROM peer_outbox WHERE event_type = 'inbox' AND expires_at > ? GROUP BY peer_id`, pm.now().Unix())
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		var cnt int
		if rows.Scan(&pid, &cnt) == nil {
			out[pid] = cnt
		}
	}
	return out
}

func (pm *PeerManager) outboxPendingForPeer(peerID string) int {
	if pm == nil || pm.db == nil || peerID == "" {
		return 0
	}
	var cnt int
	_ = pm.db.QueryRow(`SELECT COUNT(*) FROM peer_outbox WHERE peer_id = ? AND event_type = 'inbox' AND expires_at > ?`, peerID, pm.now().Unix()).Scan(&cnt)
	return cnt
}

func (pm *PeerManager) touchPeerLastOK(peerID string, force bool) {
	now := pm.now()
	shouldWrite := force
	pm.mu.Lock()
	if !shouldWrite {
		last := pm.lastPollDBSync[peerID]
		if last.IsZero() || now.Sub(last) >= peerPollLastOKFlushEvery {
			shouldWrite = true
		}
	}
	if shouldWrite {
		pm.lastPollDBSync[peerID] = now
	}
	pm.mu.Unlock()
	if shouldWrite {
		_, _ = pm.db.Exec(`UPDATE peers SET last_ok_at=? WHERE id=?`, now.Unix(), peerID)
	}
}

// ---------------------------------------------------------------- GET /api/peer/poll (server side)

func parsePollAckParam(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		id := strings.TrimSpace(s)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) > peerPollAckMaxIDs {
			return nil, fmt.Errorf("too many ack ids (max %d)", peerPollAckMaxIDs)
		}
	}
	return out, nil
}

func parsePollWaitParam(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return peerPollDefaultWaitSec
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return peerPollDefaultWaitSec
	}
	if n < 0 {
		return 0
	}
	if n > peerPollMaxWaitSec {
		return peerPollMaxWaitSec
	}
	return n
}

func makeSyntheticRevokeEvent(reason string, nowUnix int64) PeerOutboxEvent {
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "revoked"
	}
	b, _ := json.Marshal(map[string]string{"reason": r})
	return PeerOutboxEvent{
		ID:        newPeerOutboxID(),
		Type:      "revoke",
		Payload:   json.RawMessage(b),
		CreatedAt: nowUnix,
	}
}

func (pm *PeerManager) HandlePoll(w http.ResponseWriter, r *http.Request, p *Peer) {
	if pm == nil || p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if normalizePeerLinkMode(p.LinkMode) != peerLinkPullServer {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "peer not in pull mode"})
		return
	}
	ackIDs, err := parsePollAckParam(r.URL.Query().Get("ack"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if p.Status == "pending_incoming" && len(ackIDs) > 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "peer pending approval"})
		return
	}
	waitSec := parsePollWaitParam(r.URL.Query().Get("wait"))

	if p.Status == "active" && len(ackIDs) > 0 {
		acked, ackErr := pm.ackOutboxEvents(p.ID, ackIDs)
		if ackErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": ackErr.Error()})
			return
		}
		if acked > 0 {
			pm.touchPeerLastOK(p.ID, true)
			pm.notifyChanged()
		}
	}

	now := pm.now()
	waiter := &pollWaiter{
		ch:       make(chan pollWakeSignal, 1),
		replaced: make(chan struct{}),
	}
	pm.mu.Lock()
	if pm.stopped {
		pm.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	wasOnline := pm.isPullOnlineLocked(p.ID, now)
	if old := pm.pollWaiters[p.ID]; old != nil {
		old.closeReplacedLocked()
	}
	pm.pollWaiters[p.ID] = waiter
	pm.lastPollAt[p.ID] = now
	pm.mu.Unlock()

	if p.Status == "active" {
		pm.touchPeerLastOK(p.ID, false)
	}
	if !wasOnline {
		pm.notifyChanged()
	}

	revoked := false
	clientAborted := false
	dropOnlineLease := false
	defer func() {
		wentOffline := false
		pm.mu.Lock()
		isActive := pm.pollWaiters[p.ID] == waiter
		if isActive {
			delete(pm.pollWaiters, p.ID)
		}
		switch {
		case revoked:
			delete(pm.lastPollAt, p.ID)
			delete(pm.lastPollDBSync, p.ID)
		case (clientAborted || dropOnlineLease) && isActive:
			delete(pm.lastPollAt, p.ID)
			wentOffline = true
		case !clientAborted && isActive:
			pm.lastPollAt[p.ID] = pm.now()
		}
		pm.mu.Unlock()
		if wentOffline {
			pm.notifyChanged()
		}
	}()

	cur, err := pm.GetPeer(p.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if cur == nil {
		revoked = true
		writeJSON(w, http.StatusOK, peerPollResp{Events: []PeerOutboxEvent{makeSyntheticRevokeEvent("revoked", pm.now().Unix())}})
		return
	}
	switch cur.Status {
	case "paused":
		dropOnlineLease = true
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "peer paused"})
		return
	case "active":
		events, hasMore, err := pm.fetchOutboxBatch(p.ID, peerOutboxBatchLimit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if len(events) > 0 {
			pm.touchPeerLastOK(p.ID, true)
			writeJSON(w, http.StatusOK, peerPollResp{Events: events, HasMore: hasMore})
			return
		}
	case "pending_incoming":
	default:
		revoked = true
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "peer revoked"})
		return
	}

	if waitSec <= 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	timer := time.NewTimer(time.Duration(waitSec) * time.Second)
	defer timer.Stop()

	select {
	case <-waiter.replaced:
		w.WriteHeader(http.StatusNoContent)
	case sig := <-waiter.ch:
		if sig.kind == pollWakeRevoke {
			revoked = true
			writeJSON(w, http.StatusOK, peerPollResp{Events: []PeerOutboxEvent{makeSyntheticRevokeEvent(sig.reason, pm.now().Unix())}})
			return
		}
		cur, err := pm.GetPeer(p.ID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if cur == nil {
			revoked = true
			writeJSON(w, http.StatusOK, peerPollResp{Events: []PeerOutboxEvent{makeSyntheticRevokeEvent("revoked", pm.now().Unix())}})
			return
		}
		if cur.Status != "active" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		events, hasMore, err := pm.fetchOutboxBatch(p.ID, peerOutboxBatchLimit)
		if err != nil || len(events) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		pm.touchPeerLastOK(p.ID, true)
		writeJSON(w, http.StatusOK, peerPollResp{Events: events, HasMore: hasMore})
	case <-timer.C:
		w.WriteHeader(http.StatusNoContent)
	case <-r.Context().Done():
		clientAborted = true
	}
}

// ---------------------------------------------------------------- pull_client background pollers

func (pm *PeerManager) Start(ctx context.Context) {
	if pm == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pm.mu.Lock()
	if pm.started {
		pm.mu.Unlock()
		return
	}
	pm.pollerCtx, pm.pollerCancel = context.WithCancel(ctx)
	pm.started = true
	pm.stopped = false
	pm.mu.Unlock()
	pm.reconcilePollers()
}

func (pm *PeerManager) Stop(timeout time.Duration) {
	if pm == nil {
		return
	}
	pm.mu.Lock()
	pm.stopped = true
	pm.started = false
	cancel := pm.pollerCancel
	pm.pollerCancel = nil
	for pid, w := range pm.pollWaiters {
		w.closeReplacedLocked()
		delete(pm.pollWaiters, pid)
	}
	for pid, pl := range pm.pollers {
		pl.cancel()
		delete(pm.pollers, pid)
	}
	for pid := range pm.clientPollOnline {
		delete(pm.clientPollOnline, pid)
	}
	pm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		pm.pollerWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (pm *PeerManager) reconcilePollers() {
	if pm == nil {
		return
	}
	pm.mu.Lock()
	if !pm.started || pm.stopped || pm.pollerCtx == nil {
		pm.mu.Unlock()
		return
	}
	parentCtx := pm.pollerCtx
	pm.mu.Unlock()

	peers, err := pm.ListPeers()
	if err != nil {
		return
	}
	want := map[string]bool{}
	for _, p := range peers {
		if normalizePeerLinkMode(p.LinkMode) == peerLinkPullClient &&
			(p.Status == "active" || p.Status == "pending_outgoing") {
			want[p.ID] = true
		}
	}

	pm.mu.Lock()
	for pid, pl := range pm.pollers {
		if !want[pid] {
			pl.cancel()
			delete(pm.pollers, pid)
			delete(pm.clientPollOnline, pid)
		}
	}
	for pid := range want {
		if _, exists := pm.pollers[pid]; exists {
			continue
		}
		pctx, pcancel := context.WithCancel(parentCtx)
		pm.pollers[pid] = &peerPoller{peerID: pid, cancel: pcancel}
		pm.pollerWG.Add(1)
		go pm.runPeerPoller(pctx, pid)
	}
	pm.mu.Unlock()
}

func (pm *PeerManager) runPeerPoller(ctx context.Context, peerID string) {
	defer pm.pollerWG.Done()
	defer func() {
		pm.mu.Lock()
		delete(pm.clientPollOnline, peerID)
		pm.mu.Unlock()
	}()

	client := newPeerHTTPClient(peerPollClientTimeout)
	var pendingAck []string
	backoff := pm.pollBackoffBaseDuration()

	for {
		if ctx.Err() != nil {
			return
		}
		p, err := pm.GetPeer(peerID)
		if err != nil || p == nil || normalizePeerLinkMode(p.LinkMode) != peerLinkPullClient ||
			(p.Status != "active" && p.Status != "pending_outgoing") {
			return
		}
		outTok := pm.secrets.Get(p.ID)
		if outTok == "" || len(p.Addrs) == 0 {
			if sleepCtx(ctx, jitterPeerDuration(5*time.Second)) != nil {
				return
			}
			continue
		}

		q := url.Values{}
		q.Set("wait", strconv.Itoa(pm.pollWaitSeconds()))
		if p.Status == "active" && len(pendingAck) > 0 {
			q.Set("ack", strings.Join(pendingAck, ","))
		}

		var gotStatus int
		var respBody []byte
		var dialErr error
		for _, addr := range p.Addrs {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/api/peer/poll?"+q.Encode(), nil)
			if err != nil {
				dialErr = err
				continue
			}
			req.Header.Set("Authorization", "Bearer "+outTok)
			resp, err := client.Do(req)
			if err != nil {
				dialErr = err
				continue
			}
			gotStatus = resp.StatusCode
			respBody, _ = io.ReadAll(io.LimitReader(resp.Body, peerPollMaxRespBytes))
			resp.Body.Close()
			dialErr = nil
			break
		}
		if dialErr != nil {
			pm.mu.Lock()
			pm.clientPollOnline[peerID] = false
			pm.mu.Unlock()
			if sleepCtx(ctx, jitterPeerDuration(backoff)) != nil {
				return
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}

		backoff = pm.pollBackoffBaseDuration()
		switch gotStatus {
		case http.StatusNoContent:
			if p.Status == "active" {
				pendingAck = nil
			}
			pm.mu.Lock()
			was := pm.clientPollOnline[peerID]
			pm.clientPollOnline[peerID] = true
			pm.mu.Unlock()
			if !was {
				pm.notifyChanged()
			}
		case http.StatusOK:
			if p.Status == "active" {
				pendingAck = nil
			}
			pm.mu.Lock()
			was := pm.clientPollOnline[peerID]
			pm.clientPollOnline[peerID] = true
			pm.mu.Unlock()
			if !was {
				pm.notifyChanged()
			}
			var parsed peerPollResp
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				log.Printf("peer poll decode (%s): %v", peerID, err)
				continue
			}
			for _, ev := range parsed.Events {
				if pm.applyPolledEvent(peerID, ev) {
					if ev.ID != "" {
						pendingAck = append(pendingAck, ev.ID)
					}
				}
			}
		case http.StatusUnauthorized:
			if cur, _ := pm.GetPeer(peerID); cur != nil {
				_ = pm.HandleRemoteRevoke(cur, "unauthorized")
			}
			return
		case http.StatusForbidden:
			pm.mu.Lock()
			pm.clientPollOnline[peerID] = false
			pm.mu.Unlock()
			if sleepCtx(ctx, jitterPeerDuration(pm.pollPausedDuration())) != nil {
				return
			}
		case http.StatusTooManyRequests:
			if sleepCtx(ctx, jitterPeerDuration(pm.pollRetry429Duration())) != nil {
				return
			}
		default:
			if sleepCtx(ctx, jitterPeerDuration(5*time.Second)) != nil {
				return
			}
		}
	}
}

func (pm *PeerManager) applyPolledEvent(peerID string, ev PeerOutboxEvent) bool {
	p, err := pm.GetPeer(peerID)
	if err != nil || p == nil {
		return false
	}
	switch ev.Type {
	case "activate":
		var req peerPairActivateReq
		if err := json.Unmarshal(ev.Payload, &req); err != nil {
			return true
		}
		if p.Status == "pending_outgoing" {
			nowUnix := pm.now().Unix()
			if len(req.Addrs) > 0 {
				p.Addrs = selectPeerAddrs(append(p.Addrs, req.Addrs...), 6)
			}
			if b := normalizePeerBio(req.Bio); b != "" && p.Note == "" {
				p.Note = normalizePeerNote(b)
			}
			if av := sanitizePeerAvatar(req.Avatar); av != "" {
				p.Avatar = av
			}
			p.Status = "active"
			p.LastOKAt = nowUnix
			p.LastActiveAt = nowUnix
			p.UpdatedAt = nowUnix
			_ = pm.savePeer(p)
			if pm.sp != nil {
				pm.sp.mu.Lock()
				pm.sp.addEntryLocked("event", mainThread, fmt.Sprintf("「%s」已通过你的好友申请（Pull 通道已建立）", p.Name), "peer:"+p.ID, "done")
				pm.sp.mu.Unlock()
			}
			pm.notifyChanged()
		}
		return true
	case "inbox":
		var payload PeerInboxPayload
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			return true
		}
		_, code := pm.HandleInbound(p, payload)
		return code == http.StatusOK || code == http.StatusAccepted || code == http.StatusBadRequest
	case "card":
		var card struct {
			HubName string `json:"hub_name"`
			Bio     string `json:"bio"`
			Avatar  string `json:"avatar"`
		}
		if json.Unmarshal(ev.Payload, &card) == nil {
			_ = pm.HandleRemoteCardUpdate(p, card.HubName, card.Bio, card.Avatar)
		}
		return true
	case "revoke":
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(ev.Payload, &body)
		_ = pm.HandleRemoteRevoke(p, body.Reason)
		return false
	default:
		return true
	}
}
