# قرارات التكامل والتقنية

## 1. مكتبة الواجهة: lxn/walk (Win32 أصلي)
- **السبب:** كل مربع فيديو نافذة Win32 حقيقية (HWND) يمكن تسليمها لمحرك الفيديو مباشرة. البدائل المعتمدة على WebView (Wails/WebView2) تعاني مشكلة "airspace": لا يمكن وضع سطح فيديو أصلي داخل صفحة ويب دون نقل الفريمات أو نوافذ عائمة، وهذا ما طلبتَ تجنّبه صراحةً.
- **RTL:** `RightToLeftLayout/RightToLeftReading` على النافذة والحوارات. أسطح الفيديو والتايم لاين تُزال عنها خاصية المرآة (`WS_EX_LAYOUTRTL`) عمدًا حتى لا تنقلب الصورة أفقيًا (`internal/ui/app_windows.go: noMirror`). **يحتاج تأكيدًا بصريًا على ويندوز.**
- **مخاطرة معروفة:** walk غير نشطة التطوير منذ 2021. تعمل وتُبنى، لكن لا تتوقع إصلاحات من المصدر. إن ظهرت مشكلة جوهرية فالمعمارية تسمح باستبدال `internal/ui` فقط.
- تتطلب Manifest بـ Common Controls v6 (يُولَّد بـ go-winres في `build/windows/build.ps1`). بدونه يفشل التشغيل.

## 1-ب. تحديث: الواجهة الجديدة WebView2 (تحل محل walk كواجهة افتراضية)
- الاختبار الميداني أثبت حدود walk: تموضع خاطئ للصفحات مع RTL، ولا يمكن تنفيذ التصميم (ثيم داكن، خطوط، زوايا).
- الواجهة الآن صفحة HTML مدمجة داخل WebView2 (مكتبة `jchv/go-webview2`، Go خالص). الفيديو **لا يُرسم داخل الصفحة**: نوافذ Win32 أصلية يعرض فيها libmpv تُوضع فوق المربعات حسب المستطيلات التي ترسلها الصفحة (لا نقل فريمات إلى JS).
- النوافذ المنبثقة (إضافة جهاز…) تُخفي نوافذ الفيديو أثناء فتحها لأن النوافذ الأصلية تظهر فوق محتوى الصفحة.
- واجهة walk القديمة باقية كاحتياط: تُستخدم تلقائيًا إن لم يوجد WebView2 Runtime، أو يدويًا بـ `NVR_CLASSIC_UI=1`.

## 2. محرك الفيديو: libmpv (`libmpv-2.dll`) عبر `wid`
- **السبب:** mpv يعرض داخل HWND خارجي (`--wid`)، يدعم RTSP عبر FFmpeg، ويوفّر فك بالهاردوير (`hwdec=auto-safe` ← d3d11va/dxva2) **ويُبلغ بطريقة الفك الفعلية** عبر الخاصية `hwdec-current` (تظهر في شاشة التشخيص لكل جلسة).
- الربط بدون cgo: تحميل DLL وقت التشغيل (`syscall.NewLazyDLL`)، لذلك لا يحتاج البناء مترجم C، والتطبيق **يفتح شاشة الإدارة حتى لو كانت المكتبة غير موجودة** مع رسالة واضحة.
- الفريمات لا تمر عبر Go أبدًا.
- الذاكرة المؤقتة: `cache-on-disk=no`، وفي البلاي باك ذاكرة RAM فقط (32MiB أمامًا / 8MiB خلفًا). لا تسجيل ولا تصدير.
- **حدود:** mpv لا يكشف رمز حالة RTSP (401/453…)، لذلك انقطاع البث أثناء العمل يُصنَّف "انقطاع/إعادة محاولة" وليس "حد جلسات". التمييز الدقيق متاح فقط حين يأتي الخطأ من ISAPI (البحث/الاتصال).
- البديل المدروس: libVLC (`libvlc_media_player_set_hwnd`). مقبول، لكنه لا يعطي معلومة الفك الفعلي بنفس الوضوح.

## 3. Hikvision: ISAPI + RTSP (وليس Device Network SDK في النسخة الأولى)
| الوظيفة | المسار |
|---|---|
| هوية الجهاز | `GET /ISAPI/System/deviceInfo` (Digest) |
| توقيت الجهاز | `GET /ISAPI/System/time` |
| القنوات | `GET /ISAPI/ContentMgmt/InputProxy/channels` + `/status` |
| ربط القناة بمعرّفات البث | `GET /ISAPI/ContentMgmt/StreamingProxy/channels` |
| البحث عن التسجيلات | `POST /ISAPI/ContentMgmt/search` (مع ترقيم صفحات `MORE`) |
| لايف | `rtsp://host:554/Streaming/Channels/<id>` |
| بلاي باك | `rtsp://host:554/Streaming/tracks/<track>?starttime=YYYYMMDDTHHMMSSZ` |

- **لماذا ليس SDK:** HCNetSDK يتطلب تنزيلًا من بوابة Hikvision بشروط ترخيص، وعرضه يعتمد على `PlayM4` بنافذة خاصة، ولا يمكن التحقق منه هنا. ISAPI/RTSP موثّقان ويكفيان لكل وظائف النسخة الأولى. العقد `PlaybackSession.SeekTo` مصمم بحيث يمكن لاحقًا إضافة تنفيذ بالـSDK داخل الموصّل دون تغيير الواجهة.
- **ترقيم القنوات:** لا نفترض `channel*100+1`. نقرأ الربط من `StreamingProxy`. إن لم يُرجعه الجهاز نستخدم الاصطلاح ونُعلّم القناة `streamSource=derived` لتأكيده ميدانيًا (يظهر في `nvrprobe channels`).
- **التقديم الزمني:** يُنفَّذ بإعادة فتح الـtrack بـ`starttime` جديد داخل الموصّل (المسار الأكثر قابلية للنقل بين الـFirmware). RTSP Range/PAUSE على الـtracks يختلف حسب الإصدار ⇒ "غير معروف حتى الاختبار".
- **التوقيت:** داخليًا UTC دائمًا. الموقع: الكويت (UTC+3 ثابت، بلا توقيت صيفي)، والقيمة اليدوية الافتراضية للأجهزة الجديدة +180 دقيقة. كثير من أجهزة Hikvision ترسل **الوقت المحلي مع لاحقة Z**. الافتراضي: نقرأ فرق التوقيت من الجهاز ونطبّقه؛ يمكن تحديده يدويًا، أو إعلان أن الجهاز يرسل UTC حقيقيًا. **التوقيت الصيفي غير مُعالج داخل قاعدة POSIX** — في منطقة بها DST يجب اختبار فترة تعبر تغيير الساعة.
- **غير مغطى في النسخة الأولى:** قنوات DVR التناظرية (`/ISAPI/System/Video/inputs/channels`)، وتثبيت شهادة HTTPS (حاليًا تقبل الشهادة الذاتية).

## 4. التخزين
- SQLite عبر `modernc.org/sqlite` (Go خالص). ترقيات المخطط في `internal/store`.
- كلمات المرور في Windows Credential Manager (`danieljoos/wincred`، generic credential مرتبط بمستخدم ويندوز). SQLite تحفظ المرجع فقط. السجلات تمر عبر `diag.RedactingWriter` الذي يحذف `user:pass@` من أي رابط.

## 5. التزامن في البلاي باك
- مؤشر رئيسي (master clock) + جلسة مستقلة لكل كاميرا على جهازها.
- الانحراف = (وقت بدء البث + `playback-time` من mpv) − المؤشر. يُعاد التقديم إذا تجاوز 2 ثانية.
- **هذا ليس تزامنًا على مستوى الفريم.** دقة القياس محدودة بدقة `playback-time`، ولا يعرف mpv الوقت المطلق المطبوع داخل الفيديو. إذا تخطّى الـNVR فجوة داخل نفس البث سيظهر انحراف ثم يُصحَّح.

## 2026-12-09 — Snapshots allowed (change to the original "view only" constraint)
The product owner approved saving still pictures. Scope: JPEG of the decoded
frame only (live: selected tile; playback: selected lane or all lanes), saved
to Pictures\NVRViewer, never overwriting. Each picture is recorded in the
audit log with user, camera, video time and SHA-256. Video clip export / MP4 /
local recording remain NOT allowed until decided separately.

## 2026-12-09 — MP4 export allowed
Product owner approved video export. Design:
- From playback only (recorded footage), 1 s – 60 min, 1–8 cameras; new permission `export` (admin, operator; not viewer).
- Main-stream recording remuxed into MP4 by a headless libmpv (`stream-record`), no re-encoding, so quality and codec are the NVR's own.
- Saved to Videos\NVRViewer with a .txt side-car (camera, from/to, user, SHA-256). Every request and result is in the audit log.
- At most 2 exports at a time (NVR playback session limits). Runs at about real time.
- Open: whether MP4 muxing of the NVR's H.265 always succeeds (field test); H.265 patent/licensing question for redistribution remains with the lawyer.
