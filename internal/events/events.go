// Package events: the event center. Device events (from provider.EventSource)
// and app-detected events (device connection lost/restored) are classified,
// coalesced (motion floods become one row with a count) and stored; operators
// acknowledge, assign, annotate and close them. Every change is kept.
package events

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

type Severity string

const (
	Critical Severity = "critical"
	Medium   Severity = "medium"
	Info     Severity = "info"
)

// Classify maps a device event type to a severity. Unknown types are medium.
func Classify(typ string) Severity {
	switch strings.ToLower(typ) {
	case "videoloss", "shelteralarm", "tamper", "diskerror", "diskfull", "hdfull", "hderror", "nicbroken", "ipconflict",
		"illaccess", "device.offline", "recordexception", "videomismatch", "badvideo":
		return Critical
	case "vmd", "motion", "heartbeat":
		return Info
	}
	return Medium
}

// CoalesceWindow merges repeats of the same (device, channel, type).
const CoalesceWindow = 60 * time.Second

type Event struct {
	ID         int64    `json:"id"`
	TS         string   `json:"ts"`
	LastTS     string   `json:"lastTs"`
	DeviceID   string   `json:"deviceId"`
	DeviceName string   `json:"device"`
	CameraID   string   `json:"cameraId"`
	CameraName string   `json:"camera"`
	Channel    string   `json:"channel"`
	Type       string   `json:"type"`
	Severity   Severity `json:"severity"`
	Count      int      `json:"count"`
	Detail     string   `json:"detail"`
	Status     string   `json:"status"` // new | progress | closed
	Assignee   string   `json:"assignee"`
	Notes      []Note   `json:"notes"`
}

type Note struct {
	TS   string `json:"ts"`
	User string `json:"user"`
	Text string `json:"text"`
}

type Store struct {
	db  *sql.DB
	now func() time.Time
	mu  sync.Mutex
	// open coalescing rows: key → (id, last time)
	recent map[string]struct {
		id   int64
		last time.Time
	}
	OnNew func(Event) // called for every new row (not for coalesced repeats)
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, recent: map[string]struct {
		id   int64
		last time.Time
	}{}}
}

// Add records an event, merging it into a recent identical one.
func (s *Store) Add(e Event) (int64, bool, error) {
	if e.Severity == "" {
		e.Severity = Classify(e.Type)
	}
	t, err := time.Parse(time.RFC3339, e.TS)
	if err != nil {
		t = s.now().UTC()
		e.TS = t.Format(time.RFC3339)
	}
	key := e.DeviceID + "|" + e.Channel + "|" + e.Type
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.recent[key]; ok && t.Sub(r.last) < CoalesceWindow && t.Sub(r.last) > -CoalesceWindow {
		_, err := s.db.Exec(`UPDATE events SET count=count+1, last_ts=? WHERE id=?`, e.TS, r.id)
		s.recent[key] = struct {
			id   int64
			last time.Time
		}{r.id, t}
		return r.id, false, err
	}
	res, err := s.db.Exec(`INSERT INTO events(ts,last_ts,device_id,device_name,camera_id,camera_name,channel,type,severity,detail)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, e.TS, e.TS, e.DeviceID, e.DeviceName, e.CameraID, e.CameraName, e.Channel, e.Type, string(e.Severity), e.Detail)
	if err != nil {
		return 0, false, err
	}
	id, _ := res.LastInsertId()
	s.recent[key] = struct {
		id   int64
		last time.Time
	}{id, t}
	if len(s.recent) > 5000 {
		s.recent = map[string]struct {
			id   int64
			last time.Time
		}{}
	}
	e.ID, e.Count, e.Status, e.LastTS = id, 1, "new", e.TS
	if s.OnNew != nil {
		go s.OnNew(e)
	}
	return id, true, nil
}

type Filter struct {
	From, To   time.Time
	Severity   string
	Type       string
	DeviceID   string
	Status     string
	Q          string
	HideMotion bool
	Limit      int
	Offset     int
}

const cols = `id,ts,last_ts,device_id,device_name,camera_id,camera_name,channel,type,severity,count,detail,status,assignee,notes`

func (s *Store) Query(f Filter) ([]Event, int, error) {
	where := []string{"1=1"}
	var args []any
	if !f.From.IsZero() {
		where, args = append(where, "ts>=?"), append(args, f.From.UTC().Format(time.RFC3339))
	}
	if !f.To.IsZero() {
		where, args = append(where, "ts<?"), append(args, f.To.UTC().Format(time.RFC3339))
	}
	for col, v := range map[string]string{"severity": f.Severity, "type": f.Type, "device_id": f.DeviceID, "status": f.Status} {
		if v != "" {
			where, args = append(where, col+"=?"), append(args, v)
		}
	}
	if f.HideMotion {
		where = append(where, "type NOT IN ('vmd','motion')")
	}
	if q := strings.ToLower(strings.TrimSpace(f.Q)); q != "" {
		where = append(where, "(lower(device_name) LIKE ? OR lower(camera_name) LIKE ? OR lower(type) LIKE ? OR lower(detail) LIKE ?)")
		for i := 0; i < 4; i++ {
			args = append(args, "%"+q+"%")
		}
	}
	w := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(`SELECT count(*) FROM events WHERE `+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	rows, err := s.db.Query(`SELECT `+cols+` FROM events WHERE `+w+` ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var notes string
		if err := rows.Scan(&e.ID, &e.TS, &e.LastTS, &e.DeviceID, &e.DeviceName, &e.CameraID, &e.CameraName, &e.Channel, &e.Type, &e.Severity, &e.Count, &e.Detail, &e.Status, &e.Assignee, &notes); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal([]byte(notes), &e.Notes)
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// Stats for the KPI cards and the 24h histogram.
func (s *Store) Stats(since time.Time) (map[string]int, [24][3]int, error) {
	m := map[string]int{}
	var hist [24][3]int
	rows, err := s.db.Query(`SELECT ts, severity, status FROM events WHERE ts>=?`, since.UTC().Format(time.RFC3339))
	if err != nil {
		return m, hist, err
	}
	defer rows.Close()
	for rows.Next() {
		var ts, sev, st string
		if err := rows.Scan(&ts, &sev, &st); err != nil {
			return m, hist, err
		}
		m["total"]++
		m[sev]++
		m["status."+st]++
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			h := int(t.Sub(since).Hours())
			if h >= 0 && h < 24 {
				hist[h][map[string]int{"critical": 0, "medium": 1, "info": 2}[sev]]++
			}
		}
	}
	var open int
	_ = s.db.QueryRow(`SELECT count(*) FROM events WHERE status!='closed' AND severity!='info'`).Scan(&open)
	m["openAll"] = open
	return m, hist, rows.Err()
}

// Update changes status/assignee and appends a note; user is recorded.
func (s *Store) Update(id int64, user, status, assignee, note string) error {
	if status != "" && status != "new" && status != "progress" && status != "closed" {
		return fmt.Errorf("bad status %q", status)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var notes string
	if err := tx.QueryRow(`SELECT notes FROM events WHERE id=?`, id).Scan(&notes); err != nil {
		return err
	}
	var ns []Note
	_ = json.Unmarshal([]byte(notes), &ns)
	auto := []string{}
	if status != "" {
		if _, err := tx.Exec(`UPDATE events SET status=? WHERE id=?`, status, id); err != nil {
			return err
		}
		auto = append(auto, "status="+status)
	}
	if assignee != "" {
		if _, err := tx.Exec(`UPDATE events SET assignee=? WHERE id=?`, assignee, id); err != nil {
			return err
		}
		auto = append(auto, "assignee="+assignee)
	}
	text := strings.TrimSpace(note)
	if len(auto) > 0 {
		text = strings.TrimSpace(text + " [" + strings.Join(auto, ", ") + "]")
	}
	if text != "" {
		ns = append(ns, Note{TS: s.now().UTC().Format(time.RFC3339), User: user, Text: text})
		b, _ := json.Marshal(ns)
		if _, err := tx.Exec(`UPDATE events SET notes=? WHERE id=?`, string(b), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Prune keeps the last `days` of events.
func (s *Store) Prune(days int) {
	_, _ = s.db.Exec(`DELETE FROM events WHERE ts < ?`, s.now().AddDate(0, 0, -days).UTC().Format(time.RFC3339))
}
