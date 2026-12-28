package swag

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

const (
	larkDMEvent   = "im.message.receive_v1"
	larkCardEvent = "card.action.trigger"
)

var larkHubClient = &http.Client{
	Timeout:       15 * time.Second,
	Transport:     &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// superLark says whom lark-cli (on Hub or configured LarkMachine) would write to.
func (s *Server) superLark(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("receiver") {
		id, via := s.resolveLarkMachine()
		writeJSON(w, http.StatusOK, map[string]string{"machine_id": id, "via": via})
		return
	}
	ready, who, via, problem := s.larkStatus(r.Context(), r.URL.Query().Has("fresh"))
	writeJSON(w, 200, map[string]any{"ready": ready, "who": who, "via": via, "problem": problem})
}

// The paired device ID disambiguates two machines with the same display name.
// Hubs predating machine_id return only the configured name or ID in via.
func (s *Server) larkConsumerOwner(ctx context.Context, hubBase, nodeName string) (bool, error) {
	var cfg nodeConfig
	if s.node {
		cfg, _ = loadNodeConfig()
	}
	return s.ownsLarkEvents(ctx, hubBase, nodeName, cfg)
}

func (s *Server) ownsLarkEvents(ctx context.Context, hubBase, nodeName string, cfg nodeConfig) (bool, error) {
	if !s.node {
		id, want := s.resolveLarkMachine()
		return id == "" && want == "", nil
	}
	if cfg.ID == "" || cfg.Token == "" {
		return false, fmt.Errorf("missing node configuration")
	}
	if !sameLarkPairing(cfg) {
		return false, nil
	}
	if hubBase == "" {
		hubBase = cfg.Hub
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, strings.TrimRight(hubBase, "/")+"/api/super/lark?receiver=1", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := larkHubClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("hub lark status: HTTP %d", resp.StatusCode)
	}
	var st struct {
		Via       string  `json:"via"`
		MachineID *string `json:"machine_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&st); err != nil {
		return false, err
	}
	if st.MachineID != nil {
		return *st.MachineID == cfg.ID, nil
	}
	if nodeName == "" {
		nodeName = cfg.Name
	}
	via := strings.TrimSpace(st.Via)
	return via != "" && via != "hub" && (via == cfg.ID || strings.EqualFold(via, nodeName)), nil
}

func (s *Server) startLarkIMReceiveLoop(ctx context.Context, hubBase, nodeName string) {
	s.startLarkConsumer(ctx, hubBase, nodeName, larkDMEvent, &larkIMActive)
}

func (s *Server) startLarkCardCallbackLoop(ctx context.Context, hubBase string) {
	s.startLarkConsumer(ctx, hubBase, "", larkCardEvent, &larkCallbackActive)
}

func (s *Server) startLarkConsumer(ctx context.Context, hubBase, nodeName, event string, active *atomic.Bool) {
	var pair nodeConfig
	if s.node {
		pair, _ = loadNodeConfig()
	}
	var inbox *larkDMInbox
	closeInbox := func() {
		if inbox != nil {
			inbox.close()
			inbox = nil
		}
	}
	defer closeInbox()
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		bin, ownerID, _, problem := lark.get(event == larkDMEvent)
		if inbox != nil && (problem != "" || bin != inbox.bin || ownerID != inbox.owner) {
			closeInbox()
		}
		if problem != "" || bin == "" || ownerID == "" {
			if sleepCtx(ctx, 2*time.Minute) != nil {
				return
			}
			continue
		}
		if owned, err := s.ownsLarkEvents(ctx, hubBase, nodeName, pair); err != nil || !owned {
			if err == nil {
				closeInbox()
			}
			if sleepCtx(ctx, 15*time.Second) != nil {
				return
			}
			continue
		}
		if event == larkDMEvent && inbox == nil {
			var err error
			inbox, err = s.openLarkDMInbox(bin, ownerID, hubBase, pair)
			if err != nil {
				log.Print("lark inbox unavailable, retrying before subscribing")
				if sleepCtx(ctx, 15*time.Second) != nil {
					return
				}
				continue
			}
			inbox.start(ctx)
		}
		started := time.Now()
		runCtx, stop := context.WithCancel(ctx)
		go func() {
			for sleepCtx(runCtx, 15*time.Second) == nil {
				owned, err := s.ownsLarkEvents(runCtx, hubBase, nodeName, pair)
				_, currentOwner, _, _ := lark.get(false)
				if (err == nil && !owned) || currentOwner != ownerID {
					stop()
					return
				}
			}
		}()
		err := runLarkConsumer(runCtx, bin, event, active, inbox, func(line string) {
			s.handleLarkCardEvent(ctx, bin, hubBase, line)
		})
		changed := runCtx.Err() != nil
		stop()
		if ctx.Err() != nil {
			return
		}
		if changed {
			continue
		}
		if time.Since(started) > time.Minute {
			backoff = 5 * time.Second
		}
		if err != nil {
			log.Printf("lark %s consumer exited: %v (retry in %s)", event, err, backoff)
		}
		if sleepCtx(ctx, backoff) != nil {
			return
		}
		backoff = min(2*time.Minute, backoff*2)
	}
}

func runLarkConsumer(ctx context.Context, bin, event string, active *atomic.Bool, inbox *larkDMInbox, handleCard func(string)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer active.Store(false)
	cmd := exec.CommandContext(ctx, bin, "event", "consume", event, "--as", "bot")
	if inbox != nil {
		inbox.configure(cmd)
	}
	// Keep stdin open while subscribed without an io.Copy goroutine that
	// would wait for this function to return before cmd.Wait could finish.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stderrDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64<<10), 2<<20)
		for sc.Scan() {
			line := sc.Text()
			if inbox != nil && strings.Contains(line, "unknown flag") &&
				(strings.Contains(line, "--output-dir") || strings.Contains(line, "--jq")) {
				inbox.stdoutOnly = true
				log.Print("lark-cli lacks directory delivery, using synchronous NDJSON capture on reconnect")
			}
			if strings.Contains(line, "[event] ready") && strings.Contains(line, event) {
				active.Store(true)
				log.Printf("lark %s consumer ready", event)
			}
		}
		if sc.Err() != nil {
			cancel()
		}
		stderrDone <- sc.Err()
	}()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if inbox != nil {
			if inbox.captureLine(ctx, line) != nil {
				break
			}
		} else {
			go handleCard(line)
		}
	}
	if sc.Err() != nil {
		cancel()
	}
	stderrErr := <-stderrDone
	err = cmd.Wait()
	if sc.Err() != nil {
		return sc.Err()
	}
	if stderrErr != nil {
		return stderrErr
	}
	return err
}
