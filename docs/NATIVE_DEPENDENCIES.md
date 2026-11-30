# الاعتماديات الأصلية

| المكوّن | الملف | المعمارية | المصدر | إلزامي؟ |
|---|---|---|---|---|
| محرك الفيديو | `libmpv-2.dll` | Windows x64 | بناءات mpv الرسمية المشار إليها في https://mpv.io/installation/ (مثل حزمة `mpv-dev-x86_64-*` من shinchiro) | للعرض فقط. بدونها تعمل الإدارة |
| Vulkan loader | `vulkan-1.dll` | Windows x64 (System32) | يأتي مع تعريف كرت الشاشة؛ على ويندوز سيرفر/بدون GPU: LunarG Vulkan Runtime من https://vulkan.lunarg.com/sdk/home | نعم لتحميل libmpv (ثبت ميدانيًا: بدونه يفشل التحميل بخطأ 126) |
| واجهة المستخدم | Microsoft Edge WebView2 Runtime | x64 | https://developer.microsoft.com/microsoft-edge/webview2/ (Evergreen). مثبّت مسبقًا في Windows 10/11، غير موجود عادة في Windows Server — يثبّته setup.ps1 | لا: بدونه يعمل التطبيق بالواجهة القديمة |
| Credential Manager | `advapi32.dll` | نظام | ويندوز | نعم (موجود دائمًا) |
| Common Controls v6 | `comctl32.dll` | نظام | ويندوز (عبر الـManifest) | نعم |
| GPU decode | D3D11 / DXVA2 | نظام + تعريف كرت الشاشة | ويندوز | لا (يرجع لفك برمجي) |

- لا يوجد cgo. البناء يحتاج Go فقط.
- الترخيص: بناءات libmpv إما LGPL أو GPL حسب خيارات البناء. راجع ترخيص الحزمة التي توزّعها قبل التوزيع الداخلي/الخارجي.
- ضع الـDLL بجوار `NVRViewer.exe`. لا يُبحث عنه في مسارات أخرى عمدًا (تجنّب DLL hijacking من مسار PATH غير متحكم به يبقى مسؤولية التثبيت: ثبّت في `Program Files`).
- Hikvision Device Network SDK **غير مستخدم** في هذه النسخة.
