//go:build windows

package webui

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/health"
)

type healthRunner struct {
	mu      sync.Mutex
	running bool
	done    int
	total   int
	lastErr string
}

var errHealthRunning = errors.New("a health check is already running")

// startHealth runs a report in the background; progress is polled.
func (a *App) startHealth(by string) error {
	a.hr.mu.Lock()
	if a.hr.running {
		a.hr.mu.Unlock()
		return errHealthRunning
	}
	a.hr.running, a.hr.done, a.hr.total, a.hr.lastErr = true, 0, 0, ""
	a.hr.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		r, err := health.Run(ctx, a.Cat, a.HealthStore.Policy(), func(d, t int) {
			a.hr.mu.Lock()
			a.hr.done, a.hr.total = d, t
			a.hr.mu.Unlock()
		})
		if err == nil {
			_, err = a.HealthStore.Save(r)
		}
		a.hr.mu.Lock()
		a.hr.running = false
		if err != nil {
			a.hr.lastErr = err.Error()
		}
		a.hr.mu.Unlock()
		if a.Auth != nil {
			detail := ""
			if r != nil {
				detail = fmt.Sprintf("critical=%d high=%d took=%s", r.Summary["critical"], r.Summary["high"], r.Took)
			}
			if err != nil {
				detail = err.Error()
			}
			_ = a.Auth.Audit(by, "health.report", detail)
		}
	}()
	return nil
}

func (a *App) healthStatus() map[string]any {
	a.hr.mu.Lock()
	defer a.hr.mu.Unlock()
	return map[string]any{"running": a.hr.running, "done": a.hr.done, "total": a.hr.total, "error": a.hr.lastErr,
		"requiredDays": a.HealthStore.Policy().RequiredDays, "dailyHour": a.dailyHour()}
}

func (a *App) dailyHour() int {
	h, err := strconv.Atoi(a.HealthStore.Setting("health.dailyHour", "7"))
	if err != nil || h < -1 || h > 23 {
		return 7
	}
	return h // -1 = disabled
}

// healthScheduler runs the daily report at the configured hour while the app
// is open (a Windows service for unattended runs is a later step).
func (a *App) healthScheduler(stop <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		h := a.dailyHour()
		now := time.Now()
		if h < 0 || now.Hour() != h {
			continue
		}
		if last, err := a.HealthStore.Get(0); err == nil && last.GeneratedAt.Local().Format("2006-01-02") == now.Format("2006-01-02") {
			continue
		}
		_ = a.startHealth("scheduler")
	}
}

// exportHealthHTML writes a printable, self-contained report (compliance
// evidence) to the Desktop. No passwords or stream URLs are in a report.
func (a *App) exportHealthHTML(id int64) (string, error) {
	r, err := a.HealthStore.Get(id)
	if err != nil {
		return "", err
	}
	en := uiLang() == "en"
	dir, lang := "rtl", "ar"
	if en {
		dir, lang = "ltr", "en"
	}
	e := html.EscapeString
	var b strings.Builder
	fmt.Fprintf(&b, `<!doctype html><html lang="%s" dir="%s"><head><meta charset="utf-8"><title>%s</title><style>
body{font-family:Segoe UI,Tahoma,sans-serif;margin:32px;color:#111}h1{margin:0 0 4px}table{border-collapse:collapse;width:100%%;margin:12px 0 24px;font-size:13px}
th,td{border:1px solid #ccc;padding:6px 8px;text-align:start}th{background:#f2f2f2}.critical{color:#b00020;font-weight:700}.high{color:#c75100;font-weight:700}.warn{color:#8a6d00}.info{color:#555}
.cards{display:flex;gap:12px;flex-wrap:wrap}.card{border:1px solid #ccc;border-radius:8px;padding:10px 14px;min-width:120px}.card b{font-size:22px;display:block}small{color:#666}</style></head><body>`,
		lang, dir, e(tr("تقرير صحة نظام المراقبة", "Surveillance system health report")))
	fmt.Fprintf(&b, "<h1>%s</h1><small>%s %s · %s %s · %s %d %s</small>", e(tr("تقرير صحة نظام المراقبة", "Surveillance system health report")),
		e(tr("تاريخ التقرير:", "Generated:")), r.GeneratedAt.Local().Format("2006-01-02 15:04"), e(tr("المدة:", "Took:")), e(r.Took),
		e(tr("مدة الحفظ المطلوبة:", "Required retention:")), r.Policy.RequiredDays, e(tr("يومًا", "days")))
	b.WriteString(`<div class="cards" style="margin-top:16px">`)
	for _, k := range []struct{ k, ar, en string }{{"devices", "أجهزة", "devices"}, {"cameras", "كاميرات", "cameras"}, {"critical", "حرجة", "critical"},
		{"high", "عالية", "high"}, {"warn", "تنبيه", "warnings"}, {"retentionMinDays", "أقل أيام حفظ", "min retention days"}, {"retentionMedianDays", "وسيط أيام الحفظ", "median retention days"}, {"unchecked", "كاميرات حالتها غير معروفة (لم تُفحص)", "cameras NOT checked (state unknown)"}} {
		fmt.Fprintf(&b, `<div class="card"><b>%d</b>%s</div>`, r.Summary[k.k], e(tr(k.ar, k.en)))
	}
	b.WriteString(`</div><h2>` + e(tr("المشاكل", "Findings")) + `</h2><table><tr><th>` + e(tr("الخطورة", "Severity")) + `</th><th>` + e(tr("المشكلة", "Issue")) +
		`</th><th>` + e(tr("الجهاز", "Device")) + `</th><th>` + e(tr("الكاميرا", "Camera")) + `</th><th>` + e(tr("التفاصيل", "Detail")) + `</th></tr>`)
	if len(r.Findings) == 0 {
		b.WriteString(`<tr><td colspan="5">` + e(tr("لا توجد مشاكل", "No issues")) + `</td></tr>`)
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, `<tr><td class="%s">%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>`, f.Severity, e(sevName(f.Severity)), e(findingName(f.Code)), e(f.Device), e(f.Camera), e(f.Detail))
	}
	b.WriteString(`</table><h2>` + e(tr("أيام التسجيل المحفوظة لكل كاميرا", "Retained recording days per camera")) + `</h2><table><tr><th>` + e(tr("الجهاز", "Device")) +
		`</th><th>` + e(tr("الكاميرا", "Camera")) + `</th><th>` + e(tr("أيام محفوظة", "Days kept")) + `</th><th>` + e(tr("أقدم تسجيل", "Oldest recording")) +
		`</th><th>` + e(tr("مسجّل آخر 24 ساعة", "Recorded last 24h")) + `</th></tr>`)
	for _, c := range r.Cameras {
		old, days := "—", "—"
		if !c.Health.Oldest.IsZero() {
			old, days = c.Health.Oldest.Local().Format("2006-01-02 15:04"), fmt.Sprintf("%.1f", c.RetentionDays)
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>", e(c.Device), e(c.Name), days, old, c.Health.Recorded24h.Round(time.Minute))
	}
	b.WriteString(`</table><p><small>` + e(tr("حدود التقرير: لا يكشف تغطية الكاميرا (يحتاج محرك الأحداث)، ولا كلمات المرور الافتراضية (لا نجرّب كلمات مرور على الأجهزة)، ولا إعداد الكتابة فوق القديم مباشرة.",
		"Report limits: camera tampering needs the event engine; default passwords are not tested (we never try passwords on devices); the overwrite setting is not read directly.")) + `</small></p></body></html>`)
	home, _ := os.UserHomeDir()
	out := filepath.Join(home, "Desktop", "NVR-health-"+r.GeneratedAt.Local().Format("20060102-1504")+".html")
	return out, os.WriteFile(out, []byte(b.String()), 0o644)
}

func sevName(s health.Severity) string {
	return map[health.Severity][2]string{health.Critical: {"حرجة", "Critical"}, health.High: {"عالية", "High"}, health.Warn: {"تنبيه", "Warning"}, health.Info: {"معلومة", "Info"}}[s][map[bool]int{false: 0, true: 1}[uiLang() == "en"]]
}

var findingNames = map[string][2]string{
	"device.unreachable":      {"الجهاز لا يستجيب", "Device unreachable"},
	"disk.fault":              {"هارد تالف أو به مشكلة", "Disk fault"},
	"disk.none":               {"لا يوجد هارد", "No disk"},
	"clock.drift":             {"توقيت الجهاز منحرف", "Device clock drift"},
	"camera.noMotion24h":      {"لا تسجيل حركة آخر 24 ساعة (قد يكون طبيعيًا)", "No motion recorded in 24h (may be normal)"},
	"camera.recDisabled":      {"التسجيل معطّل أو لا يوجد جدول تسجيل", "Recording disabled or no schedule"},
	"security.cameraPassword": {"كاميرات كلمة مرورها ضعيفة أو افتراضية (تقييم الـNVR) — العدد", "Cameras with weak/default password (NVR verdict), count"},
	"clock.pc":                {"ساعة هذا الكمبيوتر أو كل الأجهزة بدون NTP (فرق موحّد)", "This PC clock is off, or no device uses NTP (same offset on all)"},
	"camera.neverRecorded":    {"لا يوجد أي تسجيل لهذه القناة (غير مستخدمة أو التسجيل غير مضبوط)", "No recording at all on this channel"},
	"firmware.old":            {"Firmware قديم", "Old firmware"},
	"security.adminAccount":   {"البرنامج يدخل بحساب admin", "App uses the admin account"},
	"security.http":           {"الاتصال بدون تشفير (HTTP)", "Unencrypted connection (HTTP)"},
	"camera.offline":          {"الكاميرا مفصولة", "Camera offline"},
	"camera.unchecked":        {"تعذّر فحص الكاميرا", "Camera could not be checked"},
	"camera.noRecording24h":   {"لم تسجّل آخر 24 ساعة", "No recording in 24h"},
	"retention.short":         {"أيام الحفظ أقل من المطلوب", "Retention below requirement"},
	"camera.duplicate":        {"كاميرا مكررة (مؤكد)", "Duplicate camera (definite)"},
	"camera.duplicateIP":      {"نفس IP على أكثر من جهاز", "Same IP on several devices"},
}

func findingName(code string) string {
	if n, ok := findingNames[code]; ok {
		return tr(n[0], n[1])
	}
	return code
}
