//go:build windows

package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ammarnabileg/nvr/internal/backup"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ammarnabileg/nvr/internal/auth"
)

var curLang atomic.Value // "ar" | "en"

func uiLang() string {
	if v, _ := curLang.Load().(string); v != "" {
		return v
	}
	return "ar"
}

// tr picks the string for the current UI language.
func tr(ar, en string) string {
	if uiLang() == "en" {
		return en
	}
	return ar
}

var errNotLoggedIn = errors.New("not logged in")
var errForbidden = errors.New("forbidden")

var authMessages = map[error][2]string{
	auth.ErrBadLogin:   {"اسم المستخدم أو كلمة المرور غير صحيحة", "Wrong username or password"},
	auth.ErrLocked:     {"محاولات فاشلة كثيرة. حاول بعد دقيقة", "Too many failed attempts. Try again in a minute"},
	auth.ErrWeak:       {"كلمة المرور يجب ألا تقل عن 8 أحرف", "Password must be at least 8 characters"},
	auth.ErrLastAdmin:  {"لا يمكن حذف أو تعطيل أو تخفيض آخر مسؤول نشط", "Cannot remove, disable or demote the last active admin"},
	auth.ErrBadRole:    {"دور غير صالح", "Invalid role"},
	auth.ErrBadName:    {"اسم مستخدم غير صالح (2–64 حرفًا بدون مسافات)", "Invalid username (2–64 characters, no spaces)"},
	auth.ErrUserExists: {"اسم المستخدم موجود بالفعل", "Username already exists"},
	errNotLoggedIn:     {"انتهت الجلسة. سجّل الدخول مجددًا", "Session ended. Please sign in again"},
	errForbidden:       {"ليست لديك صلاحية لهذا الإجراء", "You do not have permission for this action"},
}

// methodPerm: every bridged method that needs a signed-in user, and the
// permission it needs. Methods missing here and from publicMethods are refused.
var methodPerm = map[string]auth.Perm{
	"init": auth.PermLive, "tree": auth.PermLive, "groups": auth.PermLive,
	"live.apply": auth.PermLive, "live.rects": auth.PermLive, "live.state": auth.PermLive,
	"live.leave": auth.PermLive, "video.hidden": auth.PermLive, "live.audio": auth.PermLive, "snapshot": auth.PermLive, "snapshot.open": auth.PermLive, "live.dzoom": auth.PermLive, "window.fullscreen": auth.PermLive,
	"saveGroup": auth.PermLayouts, "saveLayout": auth.PermLayouts, "renameCamera": auth.PermLayouts,
	"pb.open": auth.PermPlayback, "pb.rects": auth.PermPlayback, "pb.state": auth.PermPlayback,
	"pb.seek": auth.PermPlayback, "pb.play": auth.PermPlayback, "pb.pause": auth.PermPlayback, "pb.leave": auth.PermPlayback,
	"devices": auth.PermDevices, "saveDevice": auth.PermDevices, "deleteDevice": auth.PermDevices,
	"testDevice": auth.PermDevices, "syncDevice": auth.PermDevices, "resetPin": auth.PermDevices,
	"diag": auth.PermDiag, "exportDiag": auth.PermDiag,
	"recStatus": auth.PermDevices, "recDiag": auth.PermDevices, "duplicates": auth.PermDevices, "models": auth.PermDevices, "setPTZModel": auth.PermDevices, "mediaHealth": auth.PermLive, "perf": auth.PermDiag, "dash": auth.PermDiag,
	"health.status": auth.PermDiag, "health.list": auth.PermDiag, "health.get": auth.PermDiag, "health.export": auth.PermDiag,
	"health.settings": auth.PermDevices, "renameOnDevice": auth.PermDevices, "manualRecord": auth.PermDevices,
}

var publicMethods = map[string]bool{"session": true, "setup": true, "login": true}

func (a *App) currentUser() *auth.User {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.user
}

// dispatch is the single gate: authentication, authorisation (enforced in Go,
// not by hiding buttons) and auditing of security-relevant actions.
func (a *App) dispatch(method string, raw json.RawMessage) (any, error) {
	var args map[string]json.RawMessage
	_ = json.Unmarshal(raw, &args)
	str := func(k string) string { var s string; _ = json.Unmarshal(args[k], &s); return s }

	if publicMethods[method] {
		return a.sessionMethod(method, str)
	}
	u := a.currentUser()
	if u == nil {
		return nil, errNotLoggedIn
	}
	switch method { // account methods for the signed-in user
	case "logout":
		a.leaveVideo()
		_ = a.Auth.Audit(u.Username, "logout", "")
		a.mu.Lock()
		a.user = nil
		a.mu.Unlock()
		return nil, nil
	case "setLang":
		l := str("lang")
		if err := a.Auth.SetLang(u.ID, l); err != nil {
			return nil, err
		}
		curLang.Store(l)
		a.mu.Lock()
		if a.user != nil {
			a.user.Lang = l
		}
		a.mu.Unlock()
		return nil, nil
	case "me.password":
		if _, err := a.Auth.Login(u.Username, str("old")); err != nil {
			return nil, err
		}
		if err := a.Auth.SetPassword(u.ID, str("new")); err != nil {
			return nil, err
		}
		_ = a.Auth.Audit(u.Username, "password.changed", "self")
		return nil, nil
	}
	switch method { // recording schedules: admin (devices permission), audited per camera
	case "sched.list", "sched.set", "sched.restore":
		if !u.Role.Can(auth.PermDevices) {
			return nil, errForbidden
		}
		var in struct {
			ID, Mode string
			Ids      []string
		}
		_ = json.Unmarshal(raw, &in)
		switch method {
		case "sched.list":
			return a.schedules(in.ID)
		case "sched.set":
			return a.setModes(u.Username, in.Ids, in.Mode), nil
		default:
			return nil, a.restoreSchedule(u.Username, in.ID)
		}
	}
	switch method {
	case "ev.list", "ev.stats":
		if !u.Role.Can(auth.PermLive) {
			return nil, errForbidden
		}
		if a.Events == nil {
			return nil, errForbidden
		}
		if method == "ev.list" {
			return a.evList(raw)
		}
		return a.evStats()
	case "ev.update":
		if !u.Role.Can(auth.PermPlayback) || a.Events == nil {
			return nil, errForbidden
		}
		return nil, a.evUpdate(u.Username, raw)
	}
	if method == "health.run" {
		if !u.Role.Can(auth.PermDiag) {
			return nil, errForbidden
		}
		return nil, a.startHealth(u.Username)
	}
	if strings.HasPrefix(method, "backup.") {
		// full configuration incl. users and device passwords: admins only
		if !u.Role.Can(auth.PermUsers) || !u.Role.Can(auth.PermDevices) {
			return nil, errForbidden
		}
		var in struct{ Pass, Data string }
		_ = json.Unmarshal(raw, &in)
		switch method {
		case "backup.export":
			res, err := a.backupExport(in.Pass)
			if err == nil {
				_ = a.Auth.Audit(u.Username, "backup.export", fmt.Sprint(res.(map[string]any)["path"]))
			}
			return res, err
		case "backup.inspect":
			return a.backupInspect(in.Data, in.Pass)
		case "backup.restore":
			res, err := a.backupRestore(in.Data, in.Pass)
			if err == nil {
				// written to the CURRENT database; the restored one replaces it at restart
				_ = a.Auth.Audit(u.Username, "backup.restore", fmt.Sprintf("staged, from %s %s", res.(backup.Manifest).Host, res.(backup.Manifest).Created.Format("2006-01-02 15:04")))
			}
			return res, err
		}
		return nil, errForbidden
	}
	if strings.HasPrefix(method, "users.") || method == "audit" {
		if !u.Role.Can(auth.PermUsers) {
			return nil, errForbidden
		}
		return a.usersMethod(u, method, raw, str)
	}
	if strings.HasPrefix(method, "export.") {
		if !u.Role.Can(auth.PermExport) {
			return nil, errForbidden
		}
		var in struct {
			Cams     []string
			From, To int64 // unix ms
			ID       int
		}
		_ = json.Unmarshal(raw, &in)
		switch method {
		case "export.start": // audited per clip when it ends (with file fingerprint)
			js, err := a.exportStart(u.Username, in.Cams, time.UnixMilli(in.From), time.UnixMilli(in.To))
			if err == nil {
				_ = a.Auth.Audit(u.Username, "export.requested", fmt.Sprintf("%s → %s: %s", time.UnixMilli(in.From).Format("2006-01-02 15:04:05"), time.UnixMilli(in.To).Format("15:04:05"), camNamesOf(a, in.Cams)))
			}
			return js, err
		case "export.list":
			return a.exportList(), nil
		case "export.cancel":
			a.exportCancel(in.ID)
			return nil, nil
		case "export.open":
			d, err := clipDir()
			if err == nil {
				err = openFolder(d)
			}
			return nil, err
		}
		return nil, errForbidden
	}
	if method == "snapshot" { // saved pictures are evidence: who, which camera, video time, fingerprint
		var in struct {
			Kind string
			Idx  int
		}
		_ = json.Unmarshal(raw, &in)
		need := auth.PermLive
		if in.Kind == "pb" {
			need = auth.PermPlayback
		}
		if !u.Role.Can(need) {
			return nil, errForbidden
		}
		rs, err := a.snapshot(in.Kind, in.Idx)
		for _, r := range rs {
			_ = a.Auth.Audit(u.Username, "snapshot."+in.Kind, fmt.Sprintf("%s @ %s → %s sha256=%s", r.Camera, r.At, filepath.Base(r.Path), r.SHA256))
		}
		return rs, err
	}
	perm, ok := methodPerm[method]
	if !ok || !u.Role.Can(perm) {
		return nil, errForbidden
	}
	res, err := a.handle(method, raw)
	if err == nil {
		a.auditAction(u, method, raw)
	}
	return res, err
}

func (a *App) sessionMethod(method string, str func(string) string) (any, error) {
	switch method {
	case "session":
		has, err := a.Auth.HasUsers()
		if err != nil {
			return nil, err
		}
		u := a.currentUser()
		out := map[string]any{"needSetup": !has, "lang": uiLang()}
		if u != nil {
			out["user"] = u
			out["perms"] = u.Role.Perms()
		}
		return out, nil
	case "setup": // first run only: create the first admin
		has, err := a.Auth.HasUsers()
		if err != nil {
			return nil, err
		}
		if has {
			return nil, errForbidden
		}
		u, err := a.Auth.Create(str("username"), str("password"), auth.Admin)
		if err != nil {
			return nil, err
		}
		_ = a.Auth.Audit(u.Username, "setup", "first admin created")
		if l := str("lang"); l == "en" || l == "ar" {
			_ = a.Auth.SetLang(u.ID, l)
			u.Lang = l
		}
		return a.signIn(u), nil
	case "login":
		u, err := a.Auth.Login(str("username"), str("password"))
		if err != nil {
			return nil, err
		}
		return a.signIn(u), nil
	}
	return nil, errForbidden
}

func (a *App) signIn(u auth.User) map[string]any {
	a.mu.Lock()
	a.user = &u
	a.mu.Unlock()
	curLang.Store(u.Lang)
	return map[string]any{"user": u, "perms": u.Role.Perms(), "lang": u.Lang}
}

// leaveVideo closes every live/playback session (logout, lock).
func (a *App) leaveVideo() {
	a.pbClose()
	a.live.close()
	a.live = newLiveState(a)
}

func (a *App) usersMethod(me *auth.User, method string, raw json.RawMessage, str func(string) string) (any, error) {
	var in struct {
		ID, Username, Password string
		Role                   auth.Role
		Disabled               bool
	}
	_ = json.Unmarshal(raw, &in)
	switch method {
	case "users.list":
		return a.Auth.List()
	case "users.create":
		u, err := a.Auth.Create(in.Username, in.Password, in.Role)
		if err == nil {
			_ = a.Auth.Audit(me.Username, "user.created", fmt.Sprintf("%s role=%s", u.Username, u.Role))
		}
		return u, err
	case "users.update":
		if err := a.Auth.Update(in.ID, in.Role, in.Disabled); err != nil {
			return nil, err
		}
		t, _ := a.Auth.Get(in.ID)
		_ = a.Auth.Audit(me.Username, "user.updated", fmt.Sprintf("%s role=%s disabled=%v", t.Username, in.Role, in.Disabled))
		return nil, nil
	case "users.password":
		if err := a.Auth.SetPassword(in.ID, in.Password); err != nil {
			return nil, err
		}
		t, _ := a.Auth.Get(in.ID)
		_ = a.Auth.Audit(me.Username, "password.reset", t.Username)
		return nil, nil
	case "users.delete":
		if in.ID == me.ID {
			return nil, errForbidden
		}
		t, _ := a.Auth.Get(in.ID)
		if err := a.Auth.Delete(in.ID); err != nil {
			return nil, err
		}
		_ = a.Auth.Audit(me.Username, "user.deleted", t.Username)
		return nil, nil
	case "audit":
		return a.Auth.AuditList(1000, str("q"))
	}
	return nil, errForbidden
}

// auditAction records who looked at what (evidence trail) and admin changes.
func (a *App) auditAction(u *auth.User, method string, raw json.RawMessage) {
	camNames := func(ids []string) string {
		var n []string
		for _, id := range ids {
			if c, err := a.Cat.Camera(id); err == nil {
				n = append(n, c.DeviceName+"/"+c.Label())
			}
		}
		return strings.Join(n, ", ")
	}
	switch method {
	case "pb.open":
		var in struct {
			Cams       []string
			Date, Time string
		}
		_ = json.Unmarshal(raw, &in)
		_ = a.Auth.Audit(u.Username, "playback.open", fmt.Sprintf("%s %s: %s", in.Date, in.Time, camNames(in.Cams)))
	case "live.apply":
		var in struct{ Cells map[int]string }
		_ = json.Unmarshal(raw, &in)
		var ids []string
		for _, id := range in.Cells {
			if id != "" {
				ids = append(ids, id)
			}
		}
		key := strings.Join(ids, ",")
		a.mu.Lock()
		changed := key != a.lastLiveAudit
		a.lastLiveAudit = key
		a.mu.Unlock()
		if changed {
			_ = a.Auth.Audit(u.Username, "live.view", camNames(ids))
		}
	case "renameOnDevice", "manualRecord":
		var in map[string]any
		_ = json.Unmarshal(raw, &in)
		detail := ""
		if id, _ := in["id"].(string); id != "" {
			if c, err := a.Cat.Camera(id); err == nil {
				detail = c.DeviceName + "/" + c.ChannelKey + " "
			}
		}
		b, _ := json.Marshal(in)
		_ = a.Auth.Audit(u.Username, "nvr."+method, detail+string(b))
	case "saveDevice", "deleteDevice", "syncDevice", "resetPin":
		var in map[string]any
		_ = json.Unmarshal(raw, &in)
		delete(in, "Password")
		b, _ := json.Marshal(in)
		_ = a.Auth.Audit(u.Username, "device."+method, string(b))
	case "saveGroup", "saveLayout", "renameCamera":
		_ = a.Auth.Audit(u.Username, method, "")
	}
}

func camNamesOf(a *App, ids []string) string {
	var n []string
	for _, id := range ids {
		if c, err := a.Cat.Camera(id); err == nil {
			n = append(n, c.DeviceName+"/"+c.Label())
		}
	}
	return strings.Join(n, ", ")
}
