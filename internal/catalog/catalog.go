// Package catalog holds devices, cameras, groups and layouts. Nothing here
// opens video: browsing/searching 1,500 cameras is pure SQLite.
package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/provider"
)

type Device struct {
	ID, Name, Vendor, Host  string
	HTTPPort, RTSPPort      int
	HTTPS                   bool
	Username                string
	SecretRef               string
	ClockAuto               bool
	ClockOffsetMin          int
	ClockWireUTC            bool
	Model, Serial, Firmware string
	LastSync                string
	LastError               string
	TLSPin                  string // set via SetTLSPin only
}

type Camera struct {
	ID          string // stable internal id
	DeviceID    string
	DeviceName  string // name of the NVR (joined)
	ChannelKey  string
	NameFromDev string
	DisplayName string
	Refs        map[string]string
	Online      bool
	Available   bool // false = confirmed missing from a full inventory
}

func (c Camera) Label() string {
	if c.DisplayName != "" {
		return c.DisplayName
	}
	return c.NameFromDev
}

func (c Camera) Channel() provider.Channel {
	return provider.Channel{Key: c.ChannelKey, Name: c.NameFromDev, Online: c.Online, Refs: c.Refs}
}

type Service struct {
	db    *sql.DB
	creds credentials.Store
}

func New(db *sql.DB, creds credentials.Store) *Service { return &Service{db: db, creds: creds} }

func NewID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// SaveDevice inserts or updates a device. If password != "" it is written to
// the credential store; SQLite keeps only the reference.
func (s *Service) SaveDevice(d *Device, password string) error {
	if d.ID == "" {
		d.ID = NewID()
	}
	if d.SecretRef == "" {
		d.SecretRef = "nvr-viewer/device/" + d.ID
	}
	if d.Vendor == "" {
		d.Vendor = "hikvision"
	}
	if password != "" {
		if err := s.creds.Put(d.SecretRef, d.Username, password); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(`INSERT INTO devices(id,name,vendor,host,http_port,rtsp_port,https,username,secret_ref,
		clock_auto,clock_offset_min,clock_wire_utc,model,serial,firmware,last_sync,last_error)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name,vendor=excluded.vendor,host=excluded.host,
		http_port=excluded.http_port,rtsp_port=excluded.rtsp_port,https=excluded.https,username=excluded.username,
		clock_auto=excluded.clock_auto,clock_offset_min=excluded.clock_offset_min,clock_wire_utc=excluded.clock_wire_utc,
		model=excluded.model,serial=excluded.serial,firmware=excluded.firmware,last_sync=excluded.last_sync,last_error=excluded.last_error`,
		d.ID, d.Name, d.Vendor, d.Host, d.HTTPPort, d.RTSPPort, d.HTTPS, d.Username, d.SecretRef,
		d.ClockAuto, d.ClockOffsetMin, d.ClockWireUTC, d.Model, d.Serial, d.Firmware, d.LastSync, d.LastError)
	return err
}

func (s *Service) DeleteDevice(id string) error {
	var ref string
	_ = s.db.QueryRow(`SELECT secret_ref FROM devices WHERE id=?`, id).Scan(&ref)
	if _, err := s.db.Exec(`DELETE FROM devices WHERE id=?`, id); err != nil {
		return err
	}
	if ref != "" {
		_ = s.creds.Delete(ref)
	}
	return nil
}

const devCols = `id,name,vendor,host,http_port,rtsp_port,https,username,secret_ref,clock_auto,clock_offset_min,clock_wire_utc,model,serial,firmware,last_sync,last_error,tls_pin`

func scanDevice(r interface{ Scan(...any) error }) (Device, error) {
	var d Device
	err := r.Scan(&d.ID, &d.Name, &d.Vendor, &d.Host, &d.HTTPPort, &d.RTSPPort, &d.HTTPS, &d.Username, &d.SecretRef,
		&d.ClockAuto, &d.ClockOffsetMin, &d.ClockWireUTC, &d.Model, &d.Serial, &d.Firmware, &d.LastSync, &d.LastError, &d.TLSPin)
	return d, err
}

func (s *Service) Devices() ([]Device, error) {
	rows, err := s.db.Query(`SELECT ` + devCols + ` FROM devices ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Service) Device(id string) (Device, error) {
	return scanDevice(s.db.QueryRow(`SELECT `+devCols+` FROM devices WHERE id=?`, id))
}

// Config resolves the connector config including the secret.
func (s *Service) Config(d Device) (provider.DeviceConfig, error) {
	_, pw, err := s.creds.Get(d.SecretRef)
	if err != nil {
		return provider.DeviceConfig{}, err
	}
	return provider.DeviceConfig{
		ID: d.ID, Vendor: d.Vendor, Host: d.Host, HTTPPort: d.HTTPPort, RTSPPort: d.RTSPPort, HTTPS: d.HTTPS,
		Username: d.Username, Password: pw, TLSPin: d.TLSPin,
		Clock: provider.ClockConfig{AutoOffset: d.ClockAuto, FixedOffset: time.Duration(d.ClockOffsetMin) * time.Minute, WireIsUTC: d.ClockWireUTC},
	}, nil
}

// SyncResult summarizes a channel merge.
type SyncResult struct{ Added, Updated, MarkedUnavailable int }

// MergeChannels upserts channels by (device, channel key). Display names,
// group membership and layout cells are preserved because camera ids never
// change. Missing channels are only marked unavailable when complete=true.
func (s *Service) MergeChannels(deviceID string, chs []provider.Channel, complete bool) (SyncResult, error) {
	var res SyncResult
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	seen := map[string]bool{}
	for _, ch := range chs {
		if ch.Key == "" || seen[ch.Key] {
			continue // duplicate keys from a buggy response must not create twins
		}
		seen[ch.Key] = true
		refs, _ := json.Marshal(ch.Refs)
		var id string
		err := tx.QueryRow(`SELECT id FROM cameras WHERE device_id=? AND channel_key=?`, deviceID, ch.Key).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.Exec(`INSERT INTO cameras(id,device_id,channel_key,device_name,refs_json,online,available) VALUES(?,?,?,?,?,?,1)`,
				NewID(), deviceID, ch.Key, ch.Name, string(refs), ch.Online)
			res.Added++
		case err == nil:
			_, err = tx.Exec(`UPDATE cameras SET device_name=?,refs_json=?,online=?,available=1 WHERE id=?`,
				ch.Name, string(refs), ch.Online, id)
			res.Updated++
		}
		if err != nil {
			return res, err
		}
	}
	if complete {
		rows, err := tx.Query(`SELECT id, channel_key FROM cameras WHERE device_id=? AND available=1`, deviceID)
		if err != nil {
			return res, err
		}
		var gone []string
		for rows.Next() {
			var id, key string
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return res, err
			}
			if !seen[key] {
				gone = append(gone, id)
			}
		}
		rows.Close()
		for _, id := range gone {
			if _, err := tx.Exec(`UPDATE cameras SET available=0 WHERE id=?`, id); err != nil {
				return res, err
			}
		}
		res.MarkedUnavailable = len(gone)
	}
	if _, err := tx.Exec(`UPDATE devices SET last_sync=?, last_error='' WHERE id=?`, time.Now().UTC().Format(time.RFC3339), deviceID); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

// Sync fetches the inventory from the device and merges it. On error, nothing
// is removed and the error is recorded on the device.
func (s *Service) Sync(ctx context.Context, d Device) (SyncResult, error) {
	p, err := provider.Get(d.Vendor)
	if err != nil {
		return SyncResult{}, err
	}
	cfg, err := s.Config(d)
	if err != nil {
		return SyncResult{}, err
	}
	chs, complete, err := p.Channels(ctx, cfg)
	if err != nil {
		s.SetDeviceError(d.ID, err)
		return SyncResult{}, err
	}
	return s.MergeChannels(d.ID, chs, complete)
}

func (s *Service) SetDeviceError(id string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_, _ = s.db.Exec(`UPDATE devices SET last_error=? WHERE id=?`, msg, id)
}

// SetTLSPin records (or, with "", clears) the pinned certificate fingerprint.
// Changing the host or HTTPS setting of a device must clear it too.
func (s *Service) SetTLSPin(deviceID, fp string) error {
	_, err := s.db.Exec(`UPDATE devices SET tls_pin=? WHERE id=?`, fp, deviceID)
	return err
}

func (s *Service) SetDisplayName(cameraID, name string) error {
	_, err := s.db.Exec(`UPDATE cameras SET display_name=? WHERE id=?`, strings.TrimSpace(name), cameraID)
	return err
}

const camSel = `SELECT c.id,c.device_id,d.name,c.channel_key,c.device_name,c.display_name,c.refs_json,c.online,c.available
	FROM cameras c JOIN devices d ON d.id=c.device_id `

func scanCams(rows *sql.Rows) ([]Camera, error) {
	defer rows.Close()
	var out []Camera
	for rows.Next() {
		var c Camera
		var refs string
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.DeviceName, &c.ChannelKey, &c.NameFromDev, &c.DisplayName, &refs, &c.Online, &c.Available); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(refs), &c.Refs)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) Camera(id string) (Camera, error) {
	rows, err := s.db.Query(camSel+`WHERE c.id=?`, id)
	if err != nil {
		return Camera{}, err
	}
	cs, err := scanCams(rows)
	if err != nil {
		return Camera{}, err
	}
	if len(cs) == 0 {
		return Camera{}, sql.ErrNoRows
	}
	return cs[0], nil
}

// Search matches camera display/device name, NVR name, or group name.
// Empty query returns all cameras. limit<=0 means no limit.
func (s *Service) Search(q string, limit int) ([]Camera, error) {
	q = "%" + strings.ToLower(strings.TrimSpace(q)) + "%"
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.Query(camSel+`WHERE lower(c.display_name) LIKE ?1 OR lower(c.device_name) LIKE ?1 OR lower(d.name) LIKE ?1
		OR c.id IN (SELECT gm.camera_id FROM group_members gm JOIN groups g ON g.id=gm.group_id WHERE lower(g.name) LIKE ?1)
		ORDER BY d.name, c.channel_key LIMIT ?2`, q, limit)
	if err != nil {
		return nil, err
	}
	return scanCams(rows)
}

// ---- groups ----

type Group struct{ ID, Name string }

func (s *Service) SaveGroup(name string, cameraIDs []string) (Group, error) {
	g := Group{Name: strings.TrimSpace(name)}
	tx, err := s.db.Begin()
	if err != nil {
		return g, err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT id FROM groups WHERE name=?`, g.Name).Scan(&g.ID); errors.Is(err, sql.ErrNoRows) {
		g.ID = NewID()
		if _, err := tx.Exec(`INSERT INTO groups(id,name) VALUES(?,?)`, g.ID, g.Name); err != nil {
			return g, err
		}
	} else if err != nil {
		return g, err
	}
	if _, err := tx.Exec(`DELETE FROM group_members WHERE group_id=?`, g.ID); err != nil {
		return g, err
	}
	for i, id := range cameraIDs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO group_members(group_id,camera_id,pos) VALUES(?,?,?)`, g.ID, id, i); err != nil {
			return g, err
		}
	}
	return g, tx.Commit()
}

func (s *Service) Groups() ([]Group, error) {
	rows, err := s.db.Query(`SELECT id,name FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Service) GroupCameras(groupID string) ([]Camera, error) {
	rows, err := s.db.Query(camSel+`JOIN group_members gm ON gm.camera_id=c.id WHERE gm.group_id=? ORDER BY gm.pos`, groupID)
	if err != nil {
		return nil, err
	}
	return scanCams(rows)
}

// ---- layouts ----

var Grids = []int{1, 4, 9, 16, 25, 36, 64}

type Layout struct {
	ID, Name string
	Grid     int
	Cells    map[int]string // cell index -> camera id
}

func (s *Service) SaveLayout(l *Layout) error {
	if l.ID == "" {
		_ = s.db.QueryRow(`SELECT id FROM layouts WHERE name=?`, l.Name).Scan(&l.ID)
		if l.ID == "" {
			l.ID = NewID()
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO layouts(id,name,grid) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,grid=excluded.grid`, l.ID, l.Name, l.Grid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM layout_cells WHERE layout_id=?`, l.ID); err != nil {
		return err
	}
	for cell, cam := range l.Cells {
		if cell < 0 || cell >= l.Grid || cam == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO layout_cells(layout_id,cell,camera_id) VALUES(?,?,?)`, l.ID, cell, cam); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) Layouts() ([]Layout, error) {
	rows, err := s.db.Query(`SELECT id,name,grid FROM layouts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []Layout
	for rows.Next() {
		l := Layout{Cells: map[int]string{}}
		if err := rows.Scan(&l.ID, &l.Name, &l.Grid); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, l)
	}
	rows.Close()
	for i := range out {
		cr, err := s.db.Query(`SELECT cell,camera_id FROM layout_cells WHERE layout_id=?`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for cr.Next() {
			var c int
			var id string
			_ = cr.Scan(&c, &id)
			out[i].Cells[c] = id
		}
		cr.Close()
	}
	return out, nil
}

// DupGroup is a set of channels that appear to be the same physical camera.
type DupGroup struct {
	Kind    string   `json:"kind"` // mac | serial (definite) | ip (possible)
	Value   string   `json:"value"`
	Cameras []Camera `json:"cameras"`
}

// Duplicates finds channels, on the same or different NVRs, that point to
// the same camera. MAC and serial matches are definite; an identical IP is
// only "possible" because branches on separate networks can reuse
// addresses. Cameras marked unavailable are ignored.
func (s *Service) Duplicates() ([]DupGroup, error) {
	cams, err := s.Search("", 0)
	if err != nil {
		return nil, err
	}
	type key struct{ kind, v string }
	groups := map[key][]Camera{}
	var order []key
	add := func(k key, c Camera) {
		if k.v == "" {
			return
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], c)
	}
	for _, c := range cams {
		if !c.Available {
			continue
		}
		add(key{"mac", strings.ToLower(c.Refs["cam.mac"])}, c)
		add(key{"serial", strings.ToUpper(strings.TrimSpace(c.Refs["cam.serial"]))}, c)
		if ip := strings.TrimSpace(c.Refs["cam.ip"]); ip != "" {
			add(key{"ip", ip + ":" + c.Refs["cam.port"]}, c)
		}
	}
	var out []DupGroup
	seen := map[string]bool{} // do not repeat an ip group already proven by mac/serial
	for _, k := range order {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		ids := make([]string, len(g))
		for i, c := range g {
			ids[i] = c.ID
		}
		sig := strings.Join(ids, ",")
		if k.kind == "ip" && seen[sig] {
			continue
		}
		seen[sig] = true
		out = append(out, DupGroup{Kind: k.kind, Value: k.v, Cameras: g})
	}
	return out, nil
}

// SaveScheduleBackup keeps the device's schedule XML from before a change.
func (s *Service) SaveScheduleBackup(cameraID, user, raw string) error {
	_, err := s.db.Exec(`INSERT INTO schedule_backups(ts,camera_id,username,raw) VALUES(?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), cameraID, user, raw)
	return err
}

// ScheduleBackup returns the most recent saved schedule of a camera.
func (s *Service) ScheduleBackup(cameraID string) (raw, ts string, err error) {
	err = s.db.QueryRow(`SELECT raw, ts FROM schedule_backups WHERE camera_id=? ORDER BY id DESC LIMIT 1`, cameraID).Scan(&raw, &ts)
	return
}
