package swag

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// lark-cli writes each filtered DM directly to its own file. Keeping that file
// through the Hub commit closes the pipe-reader / goroutine scheduling gap.
type larkDMInbox struct {
	s          *Server
	bin        string
	owner      string
	hubBase    string
	pair       nodeConfig
	dir        string
	lock       *os.File
	stdoutOnly bool
	cancel     context.CancelFunc
	done       chan struct{}
}

func (s *Server) openLarkDMInbox(bin, owner, hubBase string, pair nodeConfig) (*larkDMInbox, error) {
	root := swagDir()
	var target string
	if s.node {
		if pair.ID == "" || pair.Hub == "" || pair.Token == "" {
			return nil, errLarkWrongMachine
		}
		if hubBase == "" {
			hubBase = pair.Hub
		}
		hubBase = strings.TrimRight(hubBase, "/")
		// Include both the paired base and any explicit --hub override. Never
		// pick up a new credential while delivering an old account's messages.
		target = strings.Join([]string{"node", pair.ID, pair.Hub, hubBase, hashToken(pair.Token)}, "\x00")
	} else {
		id, _, _ := s.sup.peerManager().Identity()
		root, target = s.sup.dir, "hub:"+id
	}
	dir := filepath.Join(root, "lark-inbox", hashToken(target+"\x00"+owner), "events")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// One dispatcher per account and destination, including during upgrades
	// when two node processes may briefly coexist.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(dir), ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return &larkDMInbox{s: s, bin: bin, owner: owner, hubBase: hubBase, pair: pair, dir: dir, lock: lock}, nil
}

func (q *larkDMInbox) configure(cmd *exec.Cmd) {
	if q.stdoutOnly {
		return
	}
	// lark-cli confines --output-dir to the working directory. Filter at
	// source so group messages and other users' DMs never enter this inbox.
	cmd.Dir = filepath.Dir(q.dir)
	owner, _ := json.Marshal(q.owner)
	filter := `select(.chat_type == "p2p" and .sender_type == "user" and .sender_id == ` + string(owner) + `)`
	cmd.Args = append(cmd.Args, "--jq", filter, "--output-dir", filepath.Base(q.dir))
}

// Clients that emit NDJSON instead of writing individual files must publish
// each owner DM atomically before we advance to the next line.
func (q *larkDMInbox) captureLine(ctx context.Context, line string) error {
	ev, ok := parseLarkIMEvent(line)
	if !ok || ev.MessageID == "" || !isAllowedOwnerLarkDM(ev, q.owner) {
		return nil
	}
	path := filepath.Join(q.dir, "stdout-"+hashToken(ev.MessageID)+".json")
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		if writeFileAtomic(path, []byte(line), 0600) == nil {
			return nil
		}
		log.Print("lark inbox write failed, pausing consumption until storage recovers")
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
	}
}

func sameLarkPairing(pair nodeConfig) bool {
	cfg, ok := loadNodeConfig()
	return ok && cfg.ID == pair.ID && cfg.Hub == pair.Hub && cfg.Token == pair.Token
}

func (q *larkDMInbox) current() bool {
	if q.s.node && !sameLarkPairing(q.pair) {
		return false
	}
	_, owner, _, problem := lark.get(true)
	return problem == "" && owner == q.owner
}

func (q *larkDMInbox) start(ctx context.Context) {
	ctx, q.cancel = context.WithCancel(ctx)
	q.done = make(chan struct{})
	go func() {
		defer close(q.done)
		q.run(ctx)
	}()
}

func (q *larkDMInbox) close() {
	if q.cancel != nil {
		q.cancel()
		<-q.done
	}
	q.lock.Close()
}

func (q *larkDMInbox) run(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		if err := q.drain(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			// Never log the event, the target URL or lark-cli output.
			log.Printf("lark inbox retained pending delivery (retry in %s)", delay)
			if sleepCtx(ctx, delay) != nil {
				return
			}
			delay = min(delay*2, time.Minute)
			continue
		}
		delay = time.Second
		if sleepCtx(ctx, 500*time.Millisecond) != nil {
			return
		}
	}
}

// Process a snapshot in filename order. A failure leaves its file on disk
// without blocking other messages. A partial write is retried on the next pass.
func (q *larkDMInbox) drain(ctx context.Context) error {
	files, err := os.ReadDir(q.dir)
	if err != nil {
		return err
	}
	var failed error
	acked := make(map[string]bool)
	for _, file := range files {
		if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(q.dir, file.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			failed = err
			continue
		}
		ev, ok := parseLarkIMEvent(string(raw))
		if !ok {
			continue
		}
		if !isAllowedOwnerLarkDM(ev, q.owner) {
			_ = os.Remove(path)
			continue
		}
		dm := larkInboundDM{MessageID: ev.MessageID, Text: extractLarkIMText(ev.MessageType, ev.Content), Owner: hashToken(q.owner)}
		if dm.MessageID == "" || dm.Text == "" {
			_ = os.Remove(path)
			continue
		}
		delivered, attempted := acked[dm.MessageID]
		if attempted && !delivered {
			continue
		}
		if !attempted {
			if !q.current() {
				return errLarkWrongMachine
			}
			if q.s.node {
				err = q.forward(ctx, dm)
			} else {
				_, err = q.s.acceptLarkInboundDM("hub", dm)
			}
			acked[dm.MessageID] = err == nil
			if err != nil {
				failed = err
				continue
			}
		}
		if err := os.Remove(path); err != nil {
			failed = err
			continue
		}
		if !attempted && q.bin != "" {
			addLarkReaction(ctx, q.bin, dm.MessageID, "OK")
		}
	}
	return failed
}
