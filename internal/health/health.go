// Package health builds the daily "system health" report: for every NVR and
// camera, is it reachable, recording, keeping enough days, on time, safe.
// The rules (Evaluate) are pure and unit-tested; gathering (Run) talks to the
// devices through provider.HealthReporter.
package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/provider"
)

type Severity string

const (
	Critical Severity = "critical"
	High     Severity = "high"
	Warn     Severity = "warn"
	Info     Severity = "info"
)

var sevRank = map[Severity]int{Critical: 0, High: 1, Warn: 2, Info: 3}

// Finding is one problem in the report. Code is stable (for translation).
type Finding struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Device   string   `json:"device"`
	Camera   string   `json:"camera,omitempty"`
	CameraID string   `json:"cameraId,omitempty"`
	Detail   string   `json:"detail"`
}

type DeviceRow struct {
	ID, Name, Host string
	Health         provider.DeviceHealth
	Error          string `json:"error,omitempty"`
}

type CameraRow struct {
	ID, Name, Device, Channel string
	Online                    bool
	Health                    provider.CameraHealth
	RetentionDays             float64 `json:"retentionDays"`
	Error                     string  `json:"error,omitempty"`
	// RecMode as configured on the NVR (continuous / event / mixed / off /
	// none, "" = unknown). A motion-only camera with nothing in 24h may be
	// perfectly normal (closed store room at night).
	RecMode provider.RecMode `json:"recMode,omitempty"`
	// PasswordRisk: the NVR reports this camera's password as weak/default.
	PasswordRisk bool `json:"passwordRisk,omitempty"`
}

// eventDriven: recording only on motion/alarm (fully or part of the day).
func (c CameraRow) eventDriven() bool {
	return c.RecMode == provider.ModeEvent || c.RecMode == provider.ModeMixed
}

type Policy struct {
	RequiredDays   int           // retention the customer must keep (compliance)
	MaxClockDrift  time.Duration // beyond this: High
	WarnClockDrift time.Duration
	FirmwareMaxAge time.Duration
}

func DefaultPolicy() Policy {
	return Policy{RequiredDays: 30, MaxClockDrift: time.Minute, WarnClockDrift: 10 * time.Second, FirmwareMaxAge: 2 * 365 * 24 * time.Hour}
}

type Report struct {
	GeneratedAt time.Time      `json:"generatedAt"`
	Took        string         `json:"took"`
	Policy      Policy         `json:"policy"`
	Devices     []DeviceRow    `json:"devices"`
	Cameras     []CameraRow    `json:"cameras"`
	Findings    []Finding      `json:"findings"`
	Summary     map[string]int `json:"summary"`
	PerDevice   []DeviceRoll   `json:"perDevice"`
	Limits      []string       `json:"limits"` // what this report cannot see
}

// DeviceRoll is the per-NVR (per-branch) rollup shown on the dashboard and
// storage screens.
type DeviceRoll struct {
	Name, Host       string
	Reachable        bool
	Cameras, Online  int
	Offline, NoRec   int
	Partial          int
	MinRetentionDays float64
	Oldest           time.Time
	Disks            []provider.Disk
}

// PartialBelow: a camera that recorded less than this in 24h is "partial"
// (gaps). With motion recording this is expected, so it is shown, not alarmed.
const PartialBelow = 22 * time.Hour

// Evaluate turns gathered facts into findings. Pure function.
func Evaluate(r *Report, dups []catalog.DupGroup, now time.Time) {
	p := r.Policy
	add := func(s Severity, code, dev, cam, camID, detail string) {
		r.Findings = append(r.Findings, Finding{s, code, dev, cam, camID, detail})
	}
	pcSkew, pcSuspect := pcClockSkew(r.Devices, p.WarnClockDrift)
	if pcSuspect {
		add(High, "clock.pc", "", "", "", (-pcSkew).String())
	}
	for _, d := range r.Devices {
		h := d.Health
		if !h.Reachable {
			add(Critical, "device.unreachable", d.Name, "", "", d.Error)
			continue
		}
		healthy := 0
		for _, k := range h.Disks {
			if !diskHealthy(k.Status) {
				add(Critical, "disk.fault", d.Name, "", "", k.Name+": "+k.Status)
			} else {
				healthy++
			}
		}
		if h.DisksKnown && len(h.Disks) == 0 {
			add(Critical, "disk.none", d.Name, "", "", "")
		}
		if h.ClockKnown {
			abs := h.ClockDrift
			if pcSuspect {
				abs -= pcSkew // drift relative to the other devices, not to this PC
			}
			if abs < 0 {
				abs = -abs
			}
			switch {
			case abs > p.MaxClockDrift:
				add(High, "clock.drift", d.Name, "", "", h.ClockDrift.String())
			case abs > p.WarnClockDrift:
				add(Warn, "clock.drift", d.Name, "", "", h.ClockDrift.String())
			}
		}
		if !h.FirmwareDate.IsZero() && now.Sub(h.FirmwareDate) > p.FirmwareMaxAge {
			add(Warn, "firmware.old", d.Name, "", "", fmt.Sprintf("%s (%s)", h.Firmware, h.FirmwareDate.Format("2006-01-02")))
		}
		if h.DefaultAdminUser {
			add(Warn, "security.adminAccount", d.Name, "", "", "")
		}
		if !h.HTTPS {
			add(Info, "security.http", d.Name, "", "", "")
		}
	}
	reachable := map[string]bool{}
	for _, d := range r.Devices {
		reachable[d.Name] = d.Health.Reachable
	}
	for i := range r.Cameras {
		c := &r.Cameras[i]
		if !reachable[c.Device] {
			continue // already reported at device level
		}
		h := c.Health
		if !h.Oldest.IsZero() {
			c.RetentionDays = now.Sub(h.Oldest).Hours() / 24
		}
		switch {
		case !c.Online:
			add(High, "camera.offline", c.Device, c.Name, c.ID, "")
		case !h.Checked:
			add(Warn, "camera.unchecked", c.Device, c.Name, c.ID, c.Error)
		case c.RecMode == provider.ModeOff || c.RecMode == provider.ModeNone:
			add(Critical, "camera.recDisabled", c.Device, c.Name, c.ID, string(c.RecMode))
		case h.Recorded24h == 0 && h.Oldest.IsZero() && h.Err == nil:
			// nothing at all on the disks: unused channel or recording never configured
			add(High, "camera.neverRecorded", c.Device, c.Name, c.ID, "")
		case h.Recorded24h == 0 && c.eventDriven():
			// motion-only: no motion for a day can be normal; still worth a look
			// (covered lens, camera turned to a wall, broken motion detection)
			add(Warn, "camera.noMotion24h", c.Device, c.Name, c.ID, "")
		case h.Recorded24h == 0:
			add(Critical, "camera.noRecording24h", c.Device, c.Name, c.ID, "")
		}
		if h.Checked && !h.Oldest.IsZero() && c.RetentionDays < float64(p.RequiredDays) {
			add(High, "retention.short", c.Device, c.Name, c.ID, fmt.Sprintf("%.1f/%d", c.RetentionDays, p.RequiredDays))
		}
	}
	pwRisk := map[string]int{}
	for _, c := range r.Cameras {
		if c.PasswordRisk {
			pwRisk[c.Device]++
		}
	}
	for dev, n := range pwRisk {
		add(High, "security.cameraPassword", dev, "", "", fmt.Sprint(n))
	}
	for _, g := range dups {
		sev, code := Warn, "camera.duplicate"
		if g.Kind == "ip" {
			sev, code = Info, "camera.duplicateIP"
		}
		var names string
		for i, c := range g.Cameras {
			if i > 0 {
				names += " | "
			}
			names += c.DeviceName + "/" + c.ChannelKey + " " + c.Label()
		}
		add(sev, code, "", "", "", g.Kind+"="+g.Value+": "+names)
	}
	sort.SliceStable(r.Findings, func(i, j int) bool { return sevRank[r.Findings[i].Severity] < sevRank[r.Findings[j].Severity] })
	r.Summary = map[string]int{"devices": len(r.Devices), "cameras": len(r.Cameras)}
	for _, f := range r.Findings {
		r.Summary[string(f.Severity)]++
	}
	var ret []float64
	for _, c := range r.Cameras {
		if c.RetentionDays > 0 {
			ret = append(ret, c.RetentionDays)
		}
	}
	if len(ret) > 0 {
		sort.Float64s(ret)
		r.Summary["retentionMinDays"] = int(ret[0])
		r.Summary["retentionMedianDays"] = int(ret[len(ret)/2])
	}
	roll := map[string]*DeviceRoll{}
	for _, d := range r.Devices {
		roll[d.Name] = &DeviceRoll{Name: d.Name, Host: d.Host, Reachable: d.Health.Reachable, Disks: d.Health.Disks}
	}
	for _, c := range r.Cameras {
		dr := roll[c.Device]
		if dr == nil {
			continue
		}
		dr.Cameras++
		switch {
		case !c.Online:
			dr.Offline++
			r.Summary["offline"]++
		case c.Health.Checked && c.Health.Recorded24h == 0:
			dr.Online++
			dr.NoRec++
			r.Summary["recNone"]++
		case c.Health.Checked && c.Health.Recorded24h < PartialBelow && !c.eventDriven():
			dr.Online++
			dr.Partial++
			r.Summary["recPartial"]++
		default:
			dr.Online++
			if c.Health.Checked {
				r.Summary["recOK"]++
			}
		}
		if c.RetentionDays > 0 && (dr.MinRetentionDays == 0 || c.RetentionDays < dr.MinRetentionDays) {
			dr.MinRetentionDays = c.RetentionDays
		}
		if !c.Health.Oldest.IsZero() && (dr.Oldest.IsZero() || c.Health.Oldest.Before(dr.Oldest)) {
			dr.Oldest = c.Health.Oldest
		}
	}
	r.PerDevice = nil
	for _, d := range r.Devices {
		r.PerDevice = append(r.PerDevice, *roll[d.Name])
	}
	r.Summary["online"] = r.Summary["cameras"] - r.Summary["offline"]
	for _, c := range r.Cameras {
		if c.Online && !c.Health.Checked {
			r.Summary["unchecked"]++ // state UNKNOWN: never count these as healthy
		}
	}
	r.Limits = []string{"tamper", "overwrite"}
}

// Progress is reported while Run works.
type Progress func(done, total int)

// Run gathers facts from every device (all devices in parallel, two camera
// searches at a time per device so the NVRs are not overloaded).
func Run(ctx context.Context, cat *catalog.Service, pol Policy, prog Progress) (*Report, error) {
	start := time.Now()
	devs, err := cat.Devices()
	if err != nil {
		return nil, err
	}
	cams, err := cat.Search("", 0)
	if err != nil {
		return nil, err
	}
	r := &Report{GeneratedAt: start.UTC(), Policy: pol}
	byDev := map[string][]catalog.Camera{}
	total := 0
	for _, c := range cams {
		if c.Available {
			byDev[c.DeviceID] = append(byDev[c.DeviceID], c)
			total++
		}
	}
	var mu sync.Mutex
	done := 0
	tick := func() {
		mu.Lock()
		done++
		d := done
		mu.Unlock()
		if prog != nil {
			prog(d, total)
		}
	}
	var wg sync.WaitGroup
	for _, d := range devs {
		d := d
		wg.Add(1)
		go func() {
			defer wg.Done()
			row := DeviceRow{ID: d.ID, Name: d.Name, Host: d.Host}
			p, err := provider.Get(d.Vendor)
			var hr provider.HealthReporter
			if err == nil {
				var ok bool
				if hr, ok = p.(provider.HealthReporter); !ok {
					err = fmt.Errorf("connector has no health support")
				}
			}
			var cfg provider.DeviceConfig
			if err == nil {
				cfg, err = cat.Config(d)
			}
			if err == nil {
				c, cancel := context.WithTimeout(ctx, time.Minute)
				row.Health = hr.DeviceHealth(c, cfg)
				cancel()
				if row.Health.Err != nil {
					err = row.Health.Err
				}
			}
			if err != nil {
				row.Error = err.Error()
			}
			// online flags come from a fresh inventory, not from the catalog
			online := map[string]bool{}
			if row.Health.Reachable {
				c, cancel := context.WithTimeout(ctx, time.Minute)
				if chs, _, e := p.Channels(c, cfg); e == nil {
					for _, ch := range chs {
						online[ch.Key] = ch.Online
					}
				}
				cancel()
			}
			list := byDev[d.ID]
			rows := make([]CameraRow, len(list))
			sem := make(chan struct{}, 2)
			var cw sync.WaitGroup
			for i, c := range list {
				i, c := i, c
				rows[i] = CameraRow{ID: c.ID, Name: c.Label() + " [" + c.ChannelKey + "]", Device: d.Name, Channel: c.ChannelKey,
					PasswordRisk: c.Refs[provider.RefCamPasswordStatus] == "risk"}
				on, known := online[c.ChannelKey]
				rows[i].Online = row.Health.Reachable && (!known || on)
				if !rows[i].Online {
					tick()
					continue
				}
				cw.Add(1)
				go func() {
					defer cw.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					var h provider.CameraHealth
					for attempt := 0; attempt < 2 && ctx.Err() == nil; attempt++ {
						one, cancel := context.WithTimeout(ctx, 2*time.Minute)
						h = hr.CameraHealth(one, cfg, c.Channel(), start)
						cancel()
						if h.Err == nil || !retryable(h.Err) {
							break
						}
					}
					rows[i].Health = h
					if sm, ok := p.(provider.ScheduleManager); ok && h.Checked {
						one, cancel := context.WithTimeout(ctx, time.Minute)
						if sc, err := sm.RecordingSchedule(one, cfg, c.Channel()); err == nil {
							rows[i].RecMode = sc.Mode
						}
						cancel()
					}
					if h.Err != nil {
						rows[i].Error = h.Err.Error()
					}
					tick()
				}()
			}
			cw.Wait()
			mu.Lock()
			r.Devices = append(r.Devices, row)
			r.Cameras = append(r.Cameras, rows...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	sort.Slice(r.Devices, func(i, j int) bool { return r.Devices[i].Name < r.Devices[j].Name })
	dups, _ := cat.Duplicates()
	Evaluate(r, dups, start)
	r.Took = time.Since(start).Round(time.Second).String()
	return r, nil
}

// ---- persistence ----

type Store struct{ db *sql.DB }

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) Save(r *Report) (int64, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return 0, err
	}
	sum, _ := json.Marshal(r.Summary)
	res, err := s.db.Exec(`INSERT INTO health_reports(ts,summary,body) VALUES(?,?,?)`, r.GeneratedAt.Format(time.RFC3339), string(sum), string(body))
	if err != nil {
		return 0, err
	}
	// keep one year of reports (≈ one per day)
	_, _ = s.db.Exec(`DELETE FROM health_reports WHERE id NOT IN (SELECT id FROM health_reports ORDER BY id DESC LIMIT 400)`)
	return res.LastInsertId()
}

type Entry struct {
	ID      int64          `json:"id"`
	TS      string         `json:"ts"`
	Summary map[string]int `json:"summary"`
}

func (s *Store) List(limit int) ([]Entry, error) {
	rows, err := s.db.Query(`SELECT id,ts,summary FROM health_reports ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		var sum string
		if err := rows.Scan(&e.ID, &e.TS, &sum); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(sum), &e.Summary)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Get(id int64) (*Report, error) {
	var body string
	q := `SELECT body FROM health_reports WHERE id=?`
	var arg any = id
	if id == 0 {
		q, arg = `SELECT body FROM health_reports ORDER BY id DESC LIMIT 1`, nil
	}
	var err error
	if arg == nil {
		err = s.db.QueryRow(q).Scan(&body)
	} else {
		err = s.db.QueryRow(q, arg).Scan(&body)
	}
	if err != nil {
		return nil, err
	}
	var r Report
	return &r, json.Unmarshal([]byte(body), &r)
}

func (s *Store) Setting(k, def string) string {
	var v string
	if err := s.db.QueryRow(`SELECT v FROM settings WHERE k=?`, k).Scan(&v); err != nil {
		return def
	}
	return v
}

func (s *Store) SetSetting(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

func (s *Store) Policy() Policy {
	p := DefaultPolicy()
	if n, err := strconv.Atoi(s.Setting("health.requiredDays", "")); err == nil && n > 0 {
		p.RequiredDays = n
	}
	return p
}

// diskHealthy: Hikvision reports "idle" (also sleep/standby on some
// firmwares) for a healthy drive spun down by HDD sleep / power saving. Seen
// in the field: three "idle" drives that the NVR's own page lists as Normal.
func diskHealthy(st string) bool {
	switch strings.ToLower(st) {
	case "", "ok", "normal", "idle", "sleep", "sleeping", "standby":
		return true
	}
	return false
}

// retryable: slow NVR (deadline), dropped or truncated answer. Not auth /
// permission errors: retrying those only feeds the NVR's lockout counter.
func retryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	m := err.Error()
	return strings.Contains(m, "deadline exceeded") || strings.Contains(m, "unexpected EOF") || strings.Contains(m, "connection reset")
}

// pcClockSkew: if at least 3 devices report drifts of the same sign that agree
// within a minute, the likely culprit is this PC's clock, not every NVR.
// Returns the common drift (device minus PC).
func pcClockSkew(devs []DeviceRow, warn time.Duration) (time.Duration, bool) {
	var ds []time.Duration
	for _, d := range devs {
		if d.Health.Reachable && d.Health.ClockKnown {
			ds = append(ds, d.Health.ClockDrift)
		}
	}
	if len(ds) < 3 {
		return 0, false
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	med := ds[len(ds)/2]
	if med > -warn && med < warn {
		return 0, false
	}
	agree := 0
	for _, d := range ds {
		if (d < 0) == (med < 0) && (d-med) < 3*time.Minute && (med-d) < 3*time.Minute {
			agree++
		}
	}
	return med, agree*4 >= len(ds)*3 // 75% agree
}
