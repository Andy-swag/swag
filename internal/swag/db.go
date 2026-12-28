package swag

import (
	"database/sql"
	"encoding/json"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SQLite (WAL) is the source of truth for the super-agent: the trigger inbox,
// threads, workers, conversation, timers and settings (in ~/.swag/swag.db). The process keeps a
// recent working set in memory and upserts it back; history stays in the DB.

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=FULL;
CREATE TABLE IF NOT EXISTS kv       (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS triggers (id TEXT PRIMARY KEY, n INTEGER NOT NULL, at INTEGER NOT NULL,
                                     status TEXT NOT NULL, source TEXT NOT NULL, thread TEXT NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS triggers_status ON triggers(status);
CREATE INDEX IF NOT EXISTS triggers_thread ON triggers(thread, n);
CREATE UNIQUE INDEX IF NOT EXISTS triggers_lark_dm ON triggers(json_extract(data,'$.key'))
    WHERE source='chat' AND json_valid(data) AND json_extract(data,'$.key') GLOB 'lark:dm:*';
CREATE TABLE IF NOT EXISTS threads  (id TEXT PRIMARY KEY, last_at INTEGER NOT NULL, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workers  (name TEXT PRIMARY KEY, created_at INTEGER NOT NULL, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS entries  (id TEXT PRIMARY KEY, n INTEGER NOT NULL, at INTEGER NOT NULL, thread TEXT NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS entries_thread ON entries(thread, n);
CREATE INDEX IF NOT EXISTS entries_seq ON entries(n);
CREATE INDEX IF NOT EXISTS entries_time ON entries(at, n);
CREATE TABLE IF NOT EXISTS timers   (id TEXT PRIMARY KEY, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS peers    (
	id TEXT PRIMARY KEY,
	hub_id TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	avatar TEXT NOT NULL DEFAULT '',
	addrs TEXT NOT NULL DEFAULT '[]',
	mode TEXT NOT NULL DEFAULT 'advise',
	status TEXT NOT NULL DEFAULT 'active',
	link_mode TEXT NOT NULL DEFAULT 'direct',
	inbound_hash TEXT NOT NULL DEFAULT '',
	auto_approve_send INTEGER NOT NULL DEFAULT 0,
	sync_scope TEXT NOT NULL DEFAULT '',
	protocol_ver INTEGER NOT NULL DEFAULT 2,
	last_ok_at INTEGER NOT NULL DEFAULT 0,
	last_active_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS peer_messages (
	msg_id TEXT PRIMARY KEY,
	peer_id TEXT NOT NULL,
	topic_id TEXT NOT NULL DEFAULT '',
	thread TEXT NOT NULL DEFAULT '',
	direction TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT 'ask',
	subject TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	in_reply_to TEXT NOT NULL DEFAULT '',
	trigger_id TEXT NOT NULL DEFAULT '',
	entry_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'received',
	hop INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS peer_messages_peer_at ON peer_messages(peer_id, created_at DESC);
CREATE TABLE IF NOT EXISTS peer_outbox (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	peer_id TEXT NOT NULL,
	event_type TEXT NOT NULL,
	msg_id TEXT NOT NULL DEFAULT '',
	payload TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS peer_outbox_peer_seq ON peer_outbox(peer_id, seq ASC);
CREATE TABLE IF NOT EXISTS peer_blocklist (
	hub_id TEXT PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	blocked_at INTEGER NOT NULL,
	token_hash TEXT NOT NULL DEFAULT ''
);
`

func openDB(path string) (*sql.DB, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	checkpointWAL(db, path, false)
	return db, nil
}

func idNum(id string) int64 {
	n, _ := strconv.ParseInt(strings.TrimLeft(id, "abcdefghijklmnopqrstuvwxyz"), 10, 64)
	return n
}

func loadRows[T any](db *sql.DB, q string, into func(*T), args ...any) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return err
		}
		v := new(T)
		if json.Unmarshal([]byte(data), v) == nil {
			into(v)
		}
	}
	return rows.Err()
}

func loadState(db *sql.DB, home string) (*State, error) {
	st := defaultState(home)
	kv := map[string]string{}
	rows, err := db.Query(`SELECT k, v FROM kv`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		kv[k] = v
	}
	rows.Close()
	if v, ok := kv["seq"]; ok {
		st.Seq, _ = strconv.Atoi(v)
	}
	if v, ok := kv["settings"]; ok {
		json.Unmarshal([]byte(v), &st.Settings)
		st.Settings.migrateReply()
		st.Settings.ensureDefaults()
	}
	if v, ok := kv["policies"]; ok {
		json.Unmarshal([]byte(v), &st.Policies)
	}
	if v, ok := kv["dismissed"]; ok {
		var ids []string
		if json.Unmarshal([]byte(v), &ids) == nil {
			for _, id := range ids {
				if id != "" {
					st.Dismissed[id] = true
				}
			}
		}
	}
	if v, ok := kv["pinned"]; ok {
		var ids []string
		if json.Unmarshal([]byte(v), &ids) == nil {
			seenPin := map[string]bool{}
			for _, id := range ids {
				id = strings.TrimSpace(id)
				if id != "" && !seenPin[id] {
					seenPin[id] = true
					st.Pinned = append(st.Pinned, id)
				}
			}
			if n := len(st.Pinned); n > maxPinned {
				st.Pinned = append([]string(nil), st.Pinned[n-maxPinned:]...)
			}
		}
	}
	if v, ok := kv["read_cursor"]; ok {
		st.ReadCursor = strings.TrimSpace(v)
	}
	if v := kv["router_health"]; v != "" {
		_ = json.Unmarshal([]byte(v), &st.routerHealth)
	}

	if v := kv["worker_deliveries"]; v != "" {
		if err := json.Unmarshal([]byte(v), &st.workerDeliveries); err != nil {
			return nil, err
		}
	}
	if err := loadRows(db, `SELECT data FROM triggers WHERE status IN ('queued','confirming') OR n IN
		(SELECT n FROM triggers ORDER BY n DESC LIMIT ?) ORDER BY n`,
		func(t *Trigger) { st.Triggers = append(st.Triggers, t) }, historyWindow); err != nil {
		return nil, err
	}
	if err := loadRows(db, `SELECT data FROM (SELECT data,n FROM entries ORDER BY n DESC LIMIT ?) ORDER BY n`,
		func(e *Entry) { st.Entries = append(st.Entries, e) }, historyWindow); err != nil {
		return nil, err
	}
	if len(st.Entries) == historyWindow {
		var history []*Entry
		err := loadRows(db, `SELECT data FROM entries WHERE n < ? AND at >= ?
			AND (json_extract(data,'$.check') OR json_array_length(data,'$.options') > 0
			OR json_extract(data,'$.re.entry') IS NOT NULL) ORDER BY at, n`,
			func(e *Entry) { history = append(history, e) }, idNum(st.Entries[0].ID), time.Now().Add(-pendingMaxAge).Unix())
		if err != nil {
			return nil, err
		}
		st.olderPending = st.openCards(history, time.Now())
	}
	loadRows(db, `SELECT data FROM threads ORDER BY last_at DESC LIMIT 500`, func(t *Thread) { st.Threads[t.ID] = t })
	loadRows(db, `SELECT data FROM workers`, func(w *Worker) { st.Workers[w.Name] = w })
	loadRows(db, `SELECT data FROM timers`, func(t *Timer) { st.Timers = append(st.Timers, t) })
	return st, nil
}

// saveState upserts the in-memory working set in one transaction.
func saveState(db *sql.DB, st *State, deletedTimers []string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	put := func(q string, args ...any) {
		if err == nil {
			_, err = tx.Exec(q, args...)
		}
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	put(`INSERT INTO kv(k,v) VALUES('seq',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, strconv.Itoa(st.Seq))
	put(`INSERT INTO kv(k,v) VALUES('settings',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(st.Settings))
	put(`INSERT INTO kv(k,v) VALUES('policies',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(st.Policies))
	dismissed := make([]string, 0, len(st.Dismissed))
	for id, on := range st.Dismissed {
		if on && id != "" {
			dismissed = append(dismissed, id)
		}
	}
	sort.Slice(dismissed, func(i, j int) bool {
		ni, nj := idNum(dismissed[i]), idNum(dismissed[j])
		if ni != nj {
			return ni < nj
		}
		return dismissed[i] < dismissed[j]
	})
	put(`INSERT INTO kv(k,v) VALUES('dismissed',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(dismissed))
	pinned := st.Pinned
	if pinned == nil {
		pinned = []string{}
	}
	if len(pinned) > maxPinned {
		pinned = pinned[len(pinned)-maxPinned:]
	}
	put(`INSERT INTO kv(k,v) VALUES('pinned',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(pinned))
	put(`INSERT INTO kv(k,v) VALUES('read_cursor',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, st.ReadCursor)
	put(`INSERT INTO kv(k,v) VALUES('router_health',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(st.routerHealth))
	put(`INSERT INTO kv(k,v) VALUES('worker_deliveries',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, js(st.workerDeliveries))
	for _, t := range st.Triggers {
		put(`INSERT INTO triggers(id,n,at,status,source,thread,data) VALUES(?,?,?,?,?,?,?)
		     ON CONFLICT(id) DO UPDATE SET status=excluded.status, data=excluded.data`,
			t.ID, idNum(t.ID), t.At.Unix(), t.Status, t.Source, t.Thread, js(t))
	}
	for _, th := range st.Threads {
		put(`INSERT INTO threads(id,last_at,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET last_at=excluded.last_at, data=excluded.data`,
			th.ID, th.LastAt.Unix(), js(th))
	}
	for _, w := range st.Workers {
		put(`INSERT INTO workers(name,created_at,data) VALUES(?,?,?) ON CONFLICT(name) DO UPDATE SET data=excluded.data`,
			w.Name, w.CreatedAt.Unix(), js(w))
	}
	// Batch the history window to keep the additional read indexes cheap on flush.
	const entriesPerWrite = 64
	for start := 0; start < len(st.Entries) && err == nil; start += entriesPerWrite {
		batch := st.Entries[start:min(start+entriesPerWrite, len(st.Entries))]
		args := make([]any, 0, len(batch)*5)
		for _, e := range batch {
			args = append(args, e.ID, idNum(e.ID), e.At.Unix(), e.Thread, js(e))
		}
		put(`INSERT INTO entries(id,n,at,thread,data) VALUES `+strings.Repeat("(?,?,?,?,?),", len(batch)-1)+
			`(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data WHERE entries.data <> excluded.data`, args...)
	}
	for _, t := range st.Timers {
		put(`INSERT INTO timers(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, t.ID, js(t))
	}
	for _, id := range deletedTimers {
		put(`DELETE FROM timers WHERE id=?`, id)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// threadHistory reads older triggers of a thread straight from the DB, for
// recall beyond the in-memory working set.
func threadHistory(db *sql.DB, thread string, before int64, limit int) []*Trigger {
	var out []*Trigger
	loadRows(db, `SELECT data FROM triggers WHERE thread = ? AND n < ? ORDER BY n DESC LIMIT ?`,
		func(t *Trigger) { out = append(out, t) }, thread, before, limit)
	return out
}

// entryHistory reads a thread's chat from before entry number `before`,
// newest first, straight from the DB (memory keeps only the recent ones).
func entryHistory(db *sql.DB, thread string, before int64, limit int) []*Entry {
	var out []*Entry
	loadRows(db, `SELECT data FROM entries WHERE (thread = ? OR (? = 'chat:main' AND thread = '')) AND n < ? ORDER BY n DESC LIMIT ?`,
		func(e *Entry) { out = append(out, e) }, thread, thread, before, limit)
	return out
}

// entryHistoryUntil reads a thread's chat from before `before` down to `until`
// (inclusive) plus up to `pad` older context entries, newest first, capped at maxRows.
func entryHistoryUntil(db *sql.DB, thread string, before, until int64, pad, maxRows int) ([]*Entry, bool) {
	var out []*Entry
	loadRows(db, `SELECT data FROM entries WHERE (thread = ? OR (? = 'chat:main' AND thread = '')) AND n < ? AND n >= ? ORDER BY n DESC LIMIT ?`,
		func(e *Entry) { out = append(out, e) }, thread, thread, before, until, maxRows+1)
	if len(out) > maxRows {
		return out[:maxRows], true
	}
	if pad < 0 {
		pad = 0
	}
	tail := entryHistory(db, thread, until, pad+1)
	more := len(tail) > pad
	if more {
		tail = tail[:pad]
	}
	out = append(out, tail...)
	return out, more
}

// threadEntries reads all stored entries of a thread from SQLite, newest first.
func threadEntries(db *sql.DB, thread string) []*Entry {
	var out []*Entry
	loadRows(db, `SELECT data FROM entries WHERE (thread = ? OR (? = 'chat:main' AND thread = '')) ORDER BY n DESC`,
		func(e *Entry) { out = append(out, e) }, thread, thread)
	return out
}

// loadAgentRuns restores the models agents were started with (Herdr.runs).
func loadAgentRuns(db *sql.DB, h *Herdr) {
	m := map[string][2]string{}
	var raw string
	if db.QueryRow(`SELECT v FROM kv WHERE k='agent_runs'`).Scan(&raw) == nil {
		json.Unmarshal([]byte(raw), &m)
	}
	h.LoadRuns(m, func(m map[string][2]string) {
		b, _ := json.Marshal(m)
		if _, err := db.Exec(`INSERT INTO kv(k,v) VALUES('agent_runs',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, string(b)); err != nil {
			log.Printf("save agent runs: %v", err)
		}
	})
}

// loadAgentNames restores the names Swag gave its agents (see Herdr.named)
// and keeps them saved in the kv table.
func loadAgentNames(db *sql.DB, h *Herdr) {
	m := map[string]string{}
	var raw string
	if db.QueryRow(`SELECT v FROM kv WHERE k='agent_names'`).Scan(&raw) == nil {
		json.Unmarshal([]byte(raw), &m)
	}
	h.LoadNames(m, func(m map[string]string) {
		b, _ := json.Marshal(m)
		if _, err := db.Exec(`INSERT INTO kv(k,v) VALUES('agent_names',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, string(b)); err != nil {
			log.Printf("save agent names: %v", err)
		}
	})
}
