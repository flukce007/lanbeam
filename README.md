<a id="top"></a>

# ⚡ LanBeam

**IPv4-Only, Resumable, exFAT-Safe LAN File Transfer** (Windows Desktop App + Web UI + Android Share Sheet)

<p>
  <strong>🌐 Language / เลือกภาษา:</strong>
  &nbsp;<a href="#thai">🇹🇭 ภาษาไทย</a>
  &nbsp;|&nbsp;
  <a href="#english">🇬🇧 English</a>
</p>

---

<a id="thai"></a>

## 🇹🇭 ภาษาไทย

โปรแกรมรับส่งไฟล์ผ่าน Wi-Fi บ้าน (Windows Desktop App + Web UI + Android Share Sheet App) สร้างด้วย **Go stdlib ล้วน** (Zero external dependencies) และ **Kotlin Android SDK ล้วน**

ออกแบบมาเพื่อแก้ปัญหาที่พบบ่อยใน Google Quick Share บน Windows โดยเฉพาะ:

1. **แก้ `error 10054` / IPv6 Neighbor Discovery Stall:**
   - บังคับใช้ **IPv4 ล้วน (`tcp4` + `udp4`)** ไม่เปิด dual-stack IPv6 และไม่พึ่ง mDNS
   - ส่งแบบ **Chunked Resumable Upload (4 MiB/chunk)** + **Auto-Retry สูงสุด 15 ครั้ง** + sync offset จากเซิร์ฟเวอร์ — หาก Wi-Fi สะดุดกลางไฟล์ใหญ่หรือปิดโปรแกรมแล้วเปิดใหม่ ก็ส่งต่อจากจุดเดิมได้ทันที (เก็บชั่วคราวใน `.lanbeam-*.part`)
2. **แก้บั๊ก exFAT (`Zone.Identifier` error 123):**
   - เขียนไฟล์ตรงแบบ pure Go ไม่แตะ NTFS Alternate Data Stream → เซฟลงไดรฟ์ **exFAT** ได้โดยไม่โดนลบทิ้งตอน 99.9%
3. **แก้ปัญหาพื้นที่เต็ม (`NOT_ENOUGH_SPACE`) และการใช้งานไฟล์ใหญ่:**
   - แสดงพื้นที่ว่างทุกไดรฟ์พร้อมเปลี่ยนโฟลเดอร์ปลายทางด้วย Native Windows Folder Picker และตรวจพื้นที่ว่างล่วงหน้าก่อนรับไฟล์
   - คุม RAM แบบ Streaming (`sync.Pool` + `debug.SetMemoryLimit(256 MiB)`) รองรับไฟล์วิดีโอ 30+ GB สบายๆ

### คุณสมบัติเด่น
- **Windows Desktop App (`lanbeam.exe` ~5.6 MB):** คอมไพล์แบบ `-H=windowsgui` ไม่มีหน้าต่าง Terminal เด้ง, ฝัง Microsoft Edge WebView2 ในหน้าต่าง Win32 (Dark Title Bar + System Tray + Native Folder/File Picker)
- **Default Download Path:** สร้างและบันทึกไว้ที่ `%USERPROFILE%\Downloads\LanBeam` อัตโนมัติ (เปลี่ยนโฟลเดอร์ได้ตลอดและจำค่าไว้ใน `lanbeam-config.json`)
- **Android Share Sheet App (`LanBeam.apk` ~2.3 MB):** กด **แชร์ → LanBeam** จากแอป Files / Gallery ได้เหมือน Quick Share, ค้นหา PC อัตโนมัติผ่าน **UDP IPv4 Broadcast (`:47891`)**, และรันด้วย Foreground Service + WakeLock + Wi-Fi High Perf Lock
- **Mobile Web UI + QR Code:** สำหรับเครื่องอื่นที่ไม่ได้ลงแอป สแกน QR Code จากกล้องมือถือเพื่ออัปโหลด/ดาวน์โหลดผ่านเบราว์เซอร์ได้ทันที
- **ส่งไฟล์ 2 ทาง (PC ↔ มือถือ):** รองรับ Outbox ส่งไฟล์จาก PC ไปมือถือพร้อม HTTP Range (Resume Download)

### วิธีใช้งานครั้งแรกบน Windows
1. ดาวน์โหลด `lanbeam.exe` และ `LanBeam.apk` จากหน้า [Releases](https://github.com/flukce007/lanbeam/releases) (หรือ build เองตามขั้นตอนด้านล่าง)
2. รัน `allow-firewall.bat` (กด Yes ที่ UAC 1 ครั้ง) เพื่อเปิด Windows Firewall สำหรับ `bin\lanbeam.exe` (TCP `8765` + UDP `47891`)
3. ดับเบิลคลิก `lanbeam.exe` เพื่อเปิดโปรแกรม
4. บนมือถือ Android ติดตั้ง `LanBeam.apk` → เลือกไฟล์ในแอป Files / Gallery → กด **แชร์** → เลือก **LanBeam** → กด **ส่งเข้า PC ทันที** (หรือสแกน QR Code จากหน้าต่างโปรแกรมบน PC)

### วิธี Build เอง

#### 1. Windows Desktop App (Go 1.22+, ไม่ต้องโหลด dependency เพิ่ม)
```powershell
go test ./...
go build -ldflags="-H=windowsgui -s -w" -o bin\lanbeam.exe .\cmd\lanbeam
```

#### 2. Android App (Android SDK `compileSdk 36`)
สร้างไฟล์ `android\local.properties` ชี้ไปยัง Android SDK ของเครื่องคุณ:
```properties
sdk.dir=C\:\\Users\\<YourUser>\\AppData\\Local\\Android\\Sdk
```
จากนั้น build ด้วย Gradle:
```powershell
cd android
.\gradlew.bat assembleDebug
# ไฟล์ APK จะอยู่ที่ android\app\build\outputs\apk\debug\app-debug.apk
```

---

<a id="english"></a>

## 🇬🇧 English

A lightweight, **IPv4-only**, **resumable**, and **exFAT-safe** LAN file transfer tool between Android and Windows — built with **pure Go stdlib** (zero external dependencies) and **pure Kotlin Android SDK**.

Designed specifically to eliminate common Google Quick Share for Windows failures:

1. **Eliminates `error 10054` / IPv6 Neighbor Discovery Stalls:**
   - Forces **IPv4-only (`tcp4` + `udp4`)** networking — no dual-stack IPv6 sockets and no mDNS dependency.
   - Uses **Chunked Resumable Uploads (4 MiB chunks)** with up to **15 automatic retries** per chunk and server-side offset synchronization. Even if Wi-Fi drops mid-transfer or the app restarts, uploads resume seamlessly from `.lanbeam-*.part`.
2. **Fixes exFAT `Zone.Identifier` Failures (Win32 `error 123`):**
   - Writes directly via pure Go without touching NTFS Alternate Data Streams (`:Zone.Identifier`), so files save safely to **exFAT** external drives without being deleted at 99.9%.
3. **Handles Multi-GB Videos & Disk Space Safely:**
   - Displays free space across all Windows drives with a native Folder Picker and performs pre-flight disk space checks (`507 Insufficient Storage`) before transferring.
   - Streams uploads with bounded memory (`sync.Pool` + `debug.SetMemoryLimit(256 MiB)`), comfortably handling 30+ GB files.

### Key Features
- **Native Windows Desktop App (`lanbeam.exe`, ~5.6 MB):** Compiled with `-H=windowsgui` (no console window), hosting Microsoft Edge WebView2 directly inside a Win32 window with Windows 11 Dark Title Bar, System Tray icon, and native Windows Folder/Multi-File Pickers.
- **Sensible Default Save Path:** Automatically creates and saves to `%USERPROFILE%\Downloads\LanBeam` on first launch (customizable anytime and remembered in `lanbeam-config.json`).
- **Android Share Sheet App (`LanBeam.apk`, ~2.3 MB):** Registers `ACTION_SEND` & `ACTION_SEND_MULTIPLE` (`*/*`) so you can share straight from Files or Gallery, auto-discovers your PC over **UDP IPv4 Broadcast (`:47891`)**, and runs in a Foreground Service with `PARTIAL_WAKE_LOCK` + `WIFI_MODE_FULL_HIGH_PERF`.
- **Browser Web UI + QR Code:** Any phone without the app installed can scan the QR code on the PC app to upload/download directly from its browser.
- **Two-Way Transfer (Phone ↔ PC):** Includes a PC Outbox with HTTP Range support for resumable downloads to phones.

### Quick Start
1. Download `lanbeam.exe` and `LanBeam.apk` from [Releases](https://github.com/flukce007/lanbeam/releases) (or build from source below).
2. Run `allow-firewall.bat` once (accept UAC) to allow `bin\lanbeam.exe` through Windows Firewall (TCP `8765` + UDP `47891`).
3. Launch `lanbeam.exe` on Windows.
4. On Android, install `LanBeam.apk` → select files/videos in Files or Gallery → **Share → LanBeam** → tap **Send** (or scan the QR code with your phone camera).

### Build from Source

#### 1. Windows Desktop App (Go 1.22+, zero external dependencies)
```powershell
go test ./...
go build -ldflags="-H=windowsgui -s -w" -o bin\lanbeam.exe .\cmd\lanbeam
```

#### 2. Android App (Android SDK `compileSdk 36`)
Create `android\local.properties` pointing to your local Android SDK:
```properties
sdk.dir=C\:\\Users\\<YourUser>\\AppData\\Local\\Android\\Sdk
```
Then build with Gradle:
```powershell
cd android
.\gradlew.bat assembleDebug
# Output APK: android\app\build\outputs\apk\debug\app-debug.apk
```

<p align="right"><a href="#top">⬆ Back to Top / กลับขึ้นด้านบน</a></p>
