package swag

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

type peerCtxKey struct{}

func peerFromCtx(r *http.Request) *Peer {
	if p, ok := r.Context().Value(peerCtxKey{}).(*Peer); ok {
		return p
	}
	return nil
}

// peerRoutes mounts the isolated /api/peer/* endpoints (Collie v0.5.0 wire-compatible)
// and the owner-authenticated /api/super/peers* management endpoints.
func (s *Server) peerRoutes(mux *http.ServeMux) {
	if s.node || s.sup == nil {
		return
	}
	// Peer-to-peer endpoints (strictly isolated from owner/device auth).
	mux.HandleFunc("POST /api/peer/pair/accept", s.peerPairAccept)
	mux.Handle("POST /api/peer/pair/activate", s.peerAuth(http.HandlerFunc(s.peerPairActivate)))
	mux.Handle("GET /api/peer/ping", s.peerAuth(http.HandlerFunc(s.peerPing)))
	mux.Handle("POST /api/peer/inbox", s.peerAuth(http.HandlerFunc(s.peerInbox)))
	mux.Handle("POST /api/peer/card", s.peerAuth(http.HandlerFunc(s.peerCard)))
	mux.Handle("POST /api/peer/revoke", s.peerAuth(http.HandlerFunc(s.peerRevokeInbound)))
	mux.Handle("GET /api/peer/poll", s.peerAuth(http.HandlerFunc(s.peerPoll)))

	// Friendly /join/ redirect so clicking a Swag business-card link opens the Web UI.
	mux.HandleFunc("GET /join/", s.peerJoinRedirect)

	// Owner management endpoints (authenticated via Hub auth).
	api := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.auth(h)) }
	api("GET /api/super/peers", s.superPeersList)
	api("POST /api/super/peers/settings", s.superPeersSettings)
	api("POST /api/super/peers/invite", s.superPeersInvite)
	api("GET /api/super/peers/invite/qr", s.superPeersInviteQR)
	api("POST /api/super/peers/pair", s.superPeersPair)
	api("POST /api/super/peers/{id}/approve", s.superPeersApprove)
	api("POST /api/super/peers/{id}/reject", s.superPeersReject)
	api("PATCH /api/super/peers/{id}", s.superPeersUpdate)
	api("POST /api/super/peers/{id}/ping", s.superPeersPing)
	api("DELETE /api/super/peers/{id}", s.superPeersDelete)
	api("POST /api/super/peers/{id}/send", s.superPeersSend)
	api("GET /api/super/peers/{id}/messages", s.superPeersMessages)
	api("DELETE /api/super/peers/blocklist/{hub_id}", s.superPeersUnblock)
}

func (s *Server) peerJoinRedirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>Swag 好友名片</title><script>
location.replace("/?peer_invite=" + encodeURIComponent(location.href));
</script>`)
}

// peerAuth strictly isolates peer Bearer tokens ("clp_...") to /api/peer/*.
// A peer token can NEVER access owner endpoints, terminals, files, or settings.
func (s *Server) peerAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		pm := s.sup.peerManager()
		if pm == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "peer inbox unavailable"})
			return
		}
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			_ = sleepCtx(r.Context(), peerAuthFailDelay)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "missing bearer token"})
			return
		}
		tok := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if !isValidPeerTokenFormat(tok) {
			_ = sleepCtx(r.Context(), peerAuthFailDelay)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid peer token"})
			return
		}
		tokHash := hashToken(tok)
		p, err := pm.FindPeerByInboundHash(tokHash)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "peer lookup failed"})
			return
		}
		if p == nil {
			// Allow short-lived reverse connectivity probe during active pairing ONLY on /api/peer/ping.
			if r.URL.Path == "/api/peer/ping" && pm.hasValidPendingToken(tokHash) {
				next.ServeHTTP(w, r)
				return
			}
			_ = sleepCtx(r.Context(), peerAuthFailDelay)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		if p.Status == "revoked_by_peer" {
			_ = sleepCtx(r.Context(), peerAuthFailDelay)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "peer revoked"})
			return
		}
		if p.Status == "pending_incoming" {
			if r.URL.Path == "/api/peer/poll" && normalizePeerLinkMode(p.LinkMode) == peerLinkPullServer {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerCtxKey{}, p)))
				return
			}
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "peer pending approval"})
			return
		}
		if p.Status == "pending_outgoing" {
			if r.URL.Path == "/api/peer/pair/activate" || r.URL.Path == "/api/peer/revoke" || r.URL.Path == "/api/peer/ping" {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerCtxKey{}, p)))
				return
			}
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "peer pending activation"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerCtxKey{}, p)))
	})
}

func (s *Server) peerAddrs(r *http.Request) []string {
	var raw []string
	for _, u := range s.publicURLs {
		if norm, ok := sanitizePeerURL(u); ok {
			raw = append(raw, norm)
		}
	}
	if s.port > 0 {
		for _, u := range s.addresses(r) {
			if norm, ok := sanitizePeerURL(u); ok {
				raw = append(raw, norm)
			}
		}
	}
	if len(raw) == 0 && r != nil && r.Host != "" {
		scheme := "http://"
		if r.TLS != nil {
			scheme = "https://"
		}
		if norm, ok := sanitizePeerURL(scheme + r.Host); ok {
			raw = append(raw, norm)
		}
	}
	return selectPeerAddrs(raw, 4)
}

// ---------------------------------------------------------------- /api/peer/* handlers

func (s *Server) peerPairAccept(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pm := s.sup.peerManager()
	if pm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "peer inbox unavailable"})
		return
	}
	var req peerPairAcceptReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, peerMaxReqBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	resp, code, err := pm.AcceptPair(r.Context(), req, s.peerAddrs(r))
	if err != nil {
		if code == http.StatusUnauthorized {
			_ = sleepCtx(r.Context(), peerAuthFailDelay)
		}
		body := map[string]any{"ok": false, "error": err.Error()}
		if c := peerErrorCode(err); c != "" {
			body["code"] = c
		}
		writeJSON(w, code, body)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) peerPairActivate(w http.ResponseWriter, r *http.Request) {
	p := peerFromCtx(r)
	if p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var req peerPairActivateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, peerMaxReqBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	resp, code, err := s.sup.peerManager().ActivateOutgoingPeer(p, req, s.peerAddrs(r))
	if err != nil {
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) peerPing(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	_, hubName, enabled := pm.Identity()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"hub_name":     hubName,
		"version":      version,
		"protocol_ver": peerProtocolVer,
		"paused":       !enabled,
	})
}

func (s *Server) peerInbox(w http.ResponseWriter, r *http.Request) {
	p := peerFromCtx(r)
	if p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var payload PeerInboxPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, peerMaxReqBytes)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid or oversized JSON body (max 256 KB)"})
		return
	}
	resp, code := s.sup.peerManager().HandleInbound(p, payload)
	if code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "15")
	}
	writeJSON(w, code, resp)
}

func (s *Server) peerCard(w http.ResponseWriter, r *http.Request) {
	p := peerFromCtx(r)
	if p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var body struct {
		HubName string `json:"hub_name"`
		Bio     string `json:"bio"`
		Avatar  string `json:"avatar"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, peerMaxReqBytes)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	if err := s.sup.peerManager().HandleRemoteCardUpdate(p, body.HubName, body.Bio, body.Avatar); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) peerRevokeInbound(w http.ResponseWriter, r *http.Request) {
	p := peerFromCtx(r)
	if p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if len(strings.TrimSpace(string(raw))) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	if err := s.sup.peerManager().HandleRemoteRevoke(p, body.Reason); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) peerPoll(w http.ResponseWriter, r *http.Request) {
	p := peerFromCtx(r)
	if p == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	s.sup.peerManager().HandlePoll(w, r, p)
}

// ---------------------------------------------------------------- human Web UI guard

// isHumanBrowserSession verifies the request came from a human-operated browser
// holding an HttpOnly cookie (never a CLI Bearer token or machine worker), with
// same-origin fetch semantics and the explicit UI action header.
func (s *Server) isHumanBrowserSession(r *http.Request, expectedAction string) bool {
	if r == nil {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return false
	}
	c, err := r.Cookie(cookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	master, d := s.identity(r)
	if !master && (d == nil || d.Kind != "browser") {
		return false
	}
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs != "" && sfs != "same-origin" {
		return false
	}
	return strings.TrimSpace(r.Header.Get(peerUIActionHeader)) == expectedAction
}

func peerUpstreamHTTPStatus(code int) int {
	if code == http.StatusUnauthorized || code < 400 || code >= 600 {
		return http.StatusBadGateway
	}
	return code
}

func writePeerErrorJSON(w http.ResponseWriter, code int, err error) {
	body := map[string]any{"error": err.Error()}
	if c := peerErrorCode(err); c != "" {
		body["code"] = c
	}
	writeJSON(w, code, body)
}

// ---------------------------------------------------------------- /api/super/peers* handlers

func (s *Server) superPeersList(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	if pm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "peer manager not ready"})
		return
	}
	hubID, hubName, enabled := pm.Identity()
	peers, err := pm.ListViews()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	blocked, err := pm.ListBlocklist()
	if err != nil {
		blocked = []PeerBlockEntry{}
	}
	writeJSONETag(w, r, http.StatusOK, map[string]any{
		"hub_id":        hubID,
		"hub_name":      hubName,
		"hub_bio":       pm.HubBio(),
		"enabled":       enabled,
		"default_mode":  pm.DefaultMode(),
		"addrs":         s.peerAddrs(r),
		"peers":         peers,
		"blocklist":     blocked,
		"blocked_count": len(blocked),
		"summary":       pm.Summary(),
	})
}

func (s *Server) superPeersSettings(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		Enabled     *bool   `json:"enabled"`
		HubName     *string `json:"hub_name"`
		Bio         *string `json:"bio"`
		DefaultMode *string `json:"default_mode"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.DefaultMode != nil {
		if _, ok := normalizePeerMode(*body.DefaultMode); !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "不支持的接待级别（可选 notify | advise | propose）"})
			return
		}
	}
	name, bio, enabled, mode, err := pm.UpdateSettings(body.Enabled, body.HubName, body.DefaultMode, body.Bio)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	hubID, _, _ := pm.Identity()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"hub_id":       hubID,
		"hub_name":     name,
		"hub_bio":      bio,
		"enabled":      enabled,
		"default_mode": mode,
		"summary":      pm.Summary(),
	})
}

func (s *Server) superPeersInvite(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		Mode  string `json:"mode"`
		Reset bool   `json:"reset"`
	}
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
	}
	res, err := pm.CreateInvite(body.Mode, s.peerAddrs(r), body.Reset)
	if err != nil {
		writePeerErrorJSON(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) superPeersPair(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		InviteCode string `json:"invite_code"`
		Name       string `json:"name"`
		Mode       string `json:"mode"`
	}
	if !decode(w, r, &body) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	view, code, err := pm.PairWithInvite(ctx, body.InviteCode, body.Name, body.Mode, s.peerAddrs(r))
	if err != nil {
		writePeerErrorJSON(w, peerUpstreamHTTPStatus(code), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"peer":    view,
		"pending": view != nil && view.Status == "pending_outgoing",
	})
}

func (s *Server) superPeersApprove(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		Name string  `json:"name"`
		Mode string  `json:"mode"`
		Note *string `json:"note"`
	}
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	view, code, err := pm.ApprovePeer(ctx, r.PathValue("id"), body.Name, body.Mode, body.Note, s.peerAddrs(r))
	if err != nil {
		writeJSON(w, peerUpstreamHTTPStatus(code), map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer": view})
}

func (s *Server) superPeersReject(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		Block bool `json:"block"`
	}
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
			return
		}
	}
	block := body.Block || r.URL.Query().Get("block") == "1" || strings.EqualFold(r.URL.Query().Get("block"), "true")
	blocked, code, err := pm.RejectPeer(r.Context(), r.PathValue("id"), block)
	if err != nil {
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "blocked": blocked})
}

func (s *Server) superPeersUpdate(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var body struct {
		Name            *string   `json:"name"`
		Mode            *string   `json:"mode"`
		Status          *string   `json:"status"`
		Note            *string   `json:"note"`
		Addrs           *[]string `json:"addrs"`
		AutoApproveSend *bool     `json:"auto_approve_send"`
		SyncScope       *string   `json:"sync_scope"`
	}
	if !decode(w, r, &body) {
		return
	}
	if (body.AutoApproveSend != nil || body.SyncScope != nil) && !s.isHumanBrowserSession(r, peerUIActionToggleAuto) {
		writePeerErrorJSON(w, http.StatusForbidden, &peerCodedError{
			code: peerErrCodeHumanUI,
			msg:  "仅允许在 Swag 网页端由主人手动修改「自动放行开关与共享白名单」，禁止通过 CLI、Worker 或脚本修改",
		})
		return
	}
	view, code, err := pm.UpdatePeer(r.PathValue("id"), peerUpdateOptions{
		Name:            body.Name,
		Mode:            body.Mode,
		Status:          body.Status,
		Note:            body.Note,
		Addrs:           body.Addrs,
		AutoApproveSend: body.AutoApproveSend,
		SyncScope:       body.SyncScope,
	})
	if err != nil {
		writePeerErrorJSON(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peer": view})
}

func (s *Server) superPeersPing(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, code := s.sup.peerManager().PingPeer(ctx, r.PathValue("id"))
	writeJSON(w, code, res)
}

func (s *Server) superPeersDelete(w http.ResponseWriter, r *http.Request) {
	block := r.URL.Query().Get("block") == "1" || strings.EqualFold(r.URL.Query().Get("block"), "true")
	blocked, code, err := s.sup.peerManager().RevokePeer(r.Context(), r.PathValue("id"), block)
	if err != nil {
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "blocked": blocked})
}

func (s *Server) superPeersSend(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	var req PeerSendRequest
	if !decode(w, r, &req) {
		return
	}
	req.HumanUI = s.isHumanBrowserSession(r, peerUIActionHumanSend)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, code, err := pm.SendToPeer(ctx, r.PathValue("id"), req, s.token)
	if err != nil {
		writePeerErrorJSON(w, peerUpstreamHTTPStatus(code), err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) superPeersInviteQR(w http.ResponseWriter, r *http.Request) {
	pm := s.sup.peerManager()
	if pm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "peer manager not ready"})
		return
	}
	res, err := pm.CreateInvite("", s.peerAddrs(r), false)
	if err != nil {
		writePeerErrorJSON(w, http.StatusBadRequest, err)
		return
	}
	target := res.JoinURL
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "code") {
		target = res.InviteCode
	}
	png, err := qrcode.Encode(target, qrcode.Medium, 512)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "qr encode failed"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

func (s *Server) superPeersMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	before := strings.TrimSpace(q.Get("before"))
	page, err := s.sup.peerManager().ListPeerMessages(r.PathValue("id"), limit, before)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) superPeersUnblock(w http.ResponseWriter, r *http.Request) {
	removed, err := s.sup.peerManager().UnblockHub(r.PathValue("hub_id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "黑名单中未找到该 Hub"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
