// Package provider defines the vendor-neutral contracts every NVR connector
// implements. UI and session managers only depend on this package; protocol
// details (ISAPI, RTSP paths, SDK handles) stay inside each connector.
package provider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Support is a tri-state capability flag.
type Support int

const (
	Unknown      Support = iota // not verified yet (needs field test)
	Supported                   // verified on this device
	Unsupported                 // device reports it cannot do it
	NoPermission                // device can, the account may not
)

func (s Support) String() string {
	return [...]string{"unknown", "supported", "unsupported", "no-permission"}[s]
}

// Capabilities as discovered per device (never assumed from the model name).
type Capabilities struct {
	LiveView      Support
	SubStream     Support
	Playback      Support
	RecordSearch  Support
	PlaybackPause Support
	// FrameTimestamps reports whether the connector can expose the absolute
	// device time of the frame being rendered. RTSP+mpv cannot: only the
	// relative position since the session start.
	FrameTimestamps Support
}

// DeviceConfig is what the operator enters once. Password is resolved from the
// credential store just before use and is never persisted in SQLite.
type DeviceConfig struct {
	ID       string
	Vendor   string // "hikvision"
	Host     string
	HTTPPort int
	RTSPPort int
	HTTPS    bool
	// TLSPin is the hex SHA-256 of the device's leaf certificate (DER),
	// pinned on first successful HTTPS connection (trust on first use).
	// NVRs use self-signed certificates, so CA validation is impossible;
	// the pin is what stops a man-in-the-middle after enrolment.
	TLSPin   string
	Username string
	Password string
	// DeviceClock describes how timestamps on the wire relate to UTC.
	Clock ClockConfig
}

// ClockConfig: Hikvision NVRs commonly put device *local* wall time in
// timestamps that carry a "Z" suffix. Behaviour varies by firmware, so it is
// configurable per device and must be verified in the field.
type ClockConfig struct {
	// AutoOffset reads the device's UTC offset at connect time.
	AutoOffset bool
	// FixedOffset is used when AutoOffset is false or detection fails.
	FixedOffset time.Duration
	// WireIsUTC: true means the device really speaks UTC on the wire.
	WireIsUTC bool
}

type DeviceInfo struct {
	Name, Model, Serial, Firmware, DeviceType string
	UTCOffset                                 time.Duration // detected device offset
	TLSFingerprint                            string        // observed leaf cert SHA-256 (HTTPS only)
}

// Channel as reported by the device. Key is the connector's stable identifier
// for the channel; Refs keeps per-interface IDs (e.g. ISAPI input proxy id,
// streaming id, track id) because vendors number them differently.
type Channel struct {
	Key    string
	Name   string
	Online bool
	Refs   map[string]string
}

type Quality int

const (
	SubStream Quality = iota
	MainStream
)

// Stream is something the media engine can open. URL may contain credentials:
// never log it, use Redacted.
type Stream struct {
	URL      string
	Redacted string
	Options  map[string]string
	// StartUTC for playback streams: the device time the stream starts at.
	StartUTC time.Time
}

// RefPlaybackQuality in Channel.Refs asks a connector to play back the
// sub-stream recording ("sub") instead of the main one. Only works when the
// NVR records the sub stream too (dual-stream recording); connectors that
// cannot do it ignore it. Search always uses the main recording.
const RefPlaybackQuality = "pb.quality"

// RefCamPasswordStatus in Channel.Refs: the NVR's own verdict on the
// camera's password, as the device words it ("risk" = weak or default).
// Never derived by trying passwords.
const RefCamPasswordStatus = "cam.pwStatus"

// Segment is a recorded span in UTC, [Start, End).
type Segment struct {
	Start, End time.Time
	Ref        string // optional connector-specific playback reference
}

// LiveSession is an open live channel. For RTSP connectors it is a stream
// descriptor; for SDK connectors it may own an SDK handle.
type LiveSession interface {
	Stream() Stream
	Close() error
}

// PlaybackSession is a remote recording opened at a point in time.
type PlaybackSession interface {
	Stream() Stream
	// SeekTo moves to t. Connectors that cannot seek in-protocol reopen the
	// session internally and return the new stream.
	SeekTo(ctx context.Context, t time.Time) (Stream, error)
	Close() error
}

type DeviceProvider interface {
	TestConnection(ctx context.Context, cfg DeviceConfig) (DeviceInfo, Capabilities, error)
	// Channels returns the full inventory. complete=false means the device
	// returned a partial answer; callers must not mark missing channels gone.
	Channels(ctx context.Context, cfg DeviceConfig) (chs []Channel, complete bool, err error)
}

type LiveProvider interface {
	OpenLive(ctx context.Context, cfg DeviceConfig, ch Channel, q Quality) (LiveSession, error)
}

type PlaybackProvider interface {
	SearchRecordings(ctx context.Context, cfg DeviceConfig, ch Channel, from, to time.Time) ([]Segment, error)
	OpenPlayback(ctx context.Context, cfg DeviceConfig, ch Channel, at time.Time) (PlaybackSession, error)
}

// ---- optional management capabilities (checked with type assertions) ----

type RecState string

const (
	RecActive  RecState = "recording" // newest segment reaches (almost) now
	RecIdle    RecState = "idle"      // recorded in the window, not now
	RecNone    RecState = "none"      // nothing recorded in the window
	RecUnknown RecState = "unknown"   // could not be determined
)

type RecStatus struct {
	State   RecState
	LastEnd time.Time
	Err     error
}

// RecordingReporter tells whether the NVR is currently recording a channel.
type RecordingReporter interface {
	RecordingStatus(ctx context.Context, cfg DeviceConfig, ch Channel, now time.Time) RecStatus
}

// ChannelManager changes settings on the NVR itself (needs a device account
// with configuration rights).
type ChannelManager interface {
	RenameChannel(ctx context.Context, cfg DeviceConfig, ch Channel, name string) error
	ManualRecord(ctx context.Context, cfg DeviceConfig, ch Channel, start bool) error
}

type DiagStatus string

const (
	DiagOK      DiagStatus = "ok"
	DiagWarn    DiagStatus = "warn"
	DiagFail    DiagStatus = "fail"
	DiagUnknown DiagStatus = "unknown"
)

// DiagCheck is one step of a recording diagnosis. Raw holds the device's
// own answer (secrets removed) so a parser can be verified in the field.
type DiagCheck struct {
	ID     string     `json:"id"` // camera.online | storage | schedule | recent
	Status DiagStatus `json:"status"`
	Detail string     `json:"detail"`
	Raw    string     `json:"raw,omitempty"`
}

// RecordingDiagnoser explains why a channel is (not) recording.
type RecordingDiagnoser interface {
	DiagnoseRecording(ctx context.Context, cfg DeviceConfig, ch Channel) []DiagCheck
}

// ---- health report ----

type Disk struct {
	Name       string `json:"name"`
	Status     string `json:"status"` // "ok" or the device's word for the problem
	CapacityMB int64  `json:"capacityMB"`
	FreeMB     int64  `json:"freeMB"`
}

type DeviceHealth struct {
	Reachable        bool          `json:"reachable"`
	Err              error         `json:"-"`
	Model            string        `json:"model"`
	Firmware         string        `json:"firmware"`
	FirmwareDate     time.Time     `json:"firmwareDate"`
	ClockDrift       time.Duration `json:"clockDrift"`
	ClockKnown       bool          `json:"clockKnown"`
	Disks            []Disk        `json:"disks"`
	DisksKnown       bool          `json:"disksKnown"`
	HTTPS            bool          `json:"https"`
	DefaultAdminUser bool          `json:"defaultAdminUser"` // the app logs in as "admin"
}

type CameraHealth struct {
	Checked     bool          `json:"checked"`
	Err         error         `json:"-"`
	Recorded24h time.Duration `json:"recorded24h"`
	LastEnd     time.Time     `json:"lastEnd"`
	Oldest      time.Time     `json:"oldest"` // start of retained footage
}

// HealthReporter supplies the facts behind the daily health report.
type HealthReporter interface {
	DeviceHealth(ctx context.Context, cfg DeviceConfig) DeviceHealth
	CameraHealth(ctx context.Context, cfg DeviceConfig, ch Channel, now time.Time) CameraHealth
}

// ---- recording schedule ----

type RecMode string

const (
	ModeContinuous RecMode = "continuous"
	ModeEvent      RecMode = "event" // motion / alarm / smart events only
	ModeMixed      RecMode = "mixed" // continuous in some hours, events in others
	ModeOff        RecMode = "off"   // schedule disabled
	ModeNone       RecMode = "none"  // no schedule configured
)

type Schedule struct {
	Mode    RecMode  `json:"mode"`
	Modes   []string `json:"modes"` // device's own words, e.g. CMR, MOTION
	Enabled *bool    `json:"enabled"`
	Blocks  int      `json:"blocks"`
	Raw     string   `json:"-"`
}

// ScheduleManager reads and changes a channel's recording schedule on the NVR.
type ScheduleManager interface {
	RecordingSchedule(ctx context.Context, cfg DeviceConfig, ch Channel) (Schedule, error)
	SetRecordingMode(ctx context.Context, cfg DeviceConfig, ch Channel, mode string) (original string, err error)
	RestoreSchedule(ctx context.Context, cfg DeviceConfig, ch Channel, raw string) error
}

// ---- events ----

// DeviceEvent is one notification from an NVR (motion, line crossing, video
// loss, tampering, disk errors...). Type is the device's own word, lower-cased.
type DeviceEvent struct {
	Time    time.Time
	Type    string
	Active  bool // false = the condition ended / heartbeat
	Channel string
	Detail  string
}

// EventSource streams events until ctx ends or the connection drops.
type EventSource interface {
	Events(ctx context.Context, cfg DeviceConfig, out chan<- DeviceEvent) error
}

// Provider is the full connector.
type Provider interface {
	Vendor() string
	DeviceProvider
	LiveProvider
	PlaybackProvider
}

// ---- errors ----

type ErrKind int

const (
	KindUnknown ErrKind = iota
	KindOffline
	KindAuth
	KindPermission
	KindNotSupported
	KindSessionLimit
	KindNoRecording
	KindNativeMissing // SDK / media DLL not installed
	KindSecurity      // TLS certificate does not match the pinned one
)

func (k ErrKind) String() string {
	return [...]string{"unknown", "offline", "auth", "permission", "not-supported",
		"session-limit", "no-recording", "native-missing", "security"}[k]
}

// Error is a classified error. Detail must never include secrets.
type Error struct {
	Kind   ErrKind
	Detail string
	Err    error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Kind, e.Detail, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Kind, e.Detail)
}
func (e *Error) Unwrap() error { return e.Err }

func Errorf(k ErrKind, err error, format string, a ...any) error {
	return &Error{Kind: k, Detail: fmt.Sprintf(format, a...), Err: err}
}

// KindOf extracts the classification, KindUnknown otherwise.
func KindOf(err error) ErrKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindUnknown
}

// ---- registry ----

var (
	regMu sync.RWMutex
	reg   = map[string]Provider{}
)

func Register(p Provider) {
	regMu.Lock()
	defer regMu.Unlock()
	reg[p.Vendor()] = p
}

func Get(vendor string) (Provider, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	p, ok := reg[vendor]
	if !ok {
		return nil, Errorf(KindNotSupported, nil, "no connector for vendor %q", vendor)
	}
	return p, nil
}

func Vendors() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	var v []string
	for k := range reg {
		v = append(v, k)
	}
	sort.Strings(v)
	return v
}
