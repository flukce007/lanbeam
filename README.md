# LanBeam — IPv4-Only Resumable LAN File Transfer

โปรแกรมรับส่งไฟล์ผ่าน Wi-Fi บ้าน (Windows Desktop App + Web UI + Android Share Sheet App) สร้างด้วย **Go stdlib ล้วน** (Zero external dependencies) และ **Kotlin Android SDK ล้วน**

ออกแบบมาเพื่อแก้ปัญหาที่พบบ่อยใน Google Quick Share บน Windows:
1. **แก้ `error 10054` / IPv6 Neighbor Discovery Stall:**
   - บังคับใช้ **IPv4 ล้วน (`tcp4` + `udp4`)** ไม่เปิด dual-stack IPv6 และไม่พึ่ง mDNS
   - ส่งแบบ **Chunked Resumable Upload (4 MiB/chunk)** + **Auto-Retry สูงสุด 15 ครั้ง** + sync offset จากเซิร์ฟเวอร์ — หาก Wi-Fi สะดุดกลางไฟล์ใหญ่หรือปิดโปรแกรมแล้วเปิดใหม่ ก็ส่งต่อจากจุดเดิมได้ทันที (เก็บชั่วคราวใน `.lanbeam-*.part`)
2. **แก้บั๊ก exFAT (`Zone.Identifier` error 123):**
   - เขียนไฟล์ตรงแบบ pure Go ไม่แตะ NTFS Alternate Data Stream → เซฟลงไดรฟ์ **exFAT** ได้โดยไม่โดนลบทิ้งตอน 99.9%
3. **แก้ปัญหาพื้นที่เต็ม (`NOT_ENOUGH_SPACE`) และการใช้งานไฟล์ใหญ่:**
   - แสดงพื้นที่ว่างทุกไดรฟ์พร้อมเปลี่ยนโฟลเดอร์ปลายทางด้วย Native Windows Folder Picker และตรวจพื้นที่ว่างล่วงหน้าก่อนรับไฟล์
   - คุม RAM แบบ Streaming (`sync.Pool` + `debug.SetMemoryLimit(256 MiB)`) รองรับไฟล์วิดีโอ 30+ GB สบายๆ

## คุณสมบัติเด่น
- **Windows Desktop App (`lanbeam.exe` ~5.6 MB):** คอมไพล์แบบ `-H=windowsgui` ไม่มีหน้าต่าง Terminal เด้ง, ฝัง Microsoft Edge WebView2 ในหน้าต่าง Win32 (Dark Title Bar + System Tray + Native Folder/File Picker)
- **Default Download Path:** สร้างและบันทึกไว้ที่ `%USERPROFILE%\Downloads\LanBeam` อัตโนมัติ (เปลี่ยนโฟลเดอร์ได้ตลอดและจำค่าไว้ใน `lanbeam-config.json`)
- **Android Share Sheet App (`LanBeam.apk` ~2.3 MB):** กด **แชร์ → LanBeam** จากแอป Files / Gallery ได้เหมือน Quick Share, ค้นหา PC อัตโนมัติผ่าน **UDP IPv4 Broadcast (`:47891`)**, และรันด้วย Foreground Service + WakeLock + Wi-Fi High Perf Lock
- **Mobile Web UI + QR Code:** สำหรับเครื่องอื่นที่ไม่ได้ลงแอป สแกน QR Code จากกล้องมือถือเพื่ออัปโหลด/ดาวน์โหลดผ่านเบราว์เซอร์ได้ทันที

## วิธี Build

### 1. Windows Desktop App (Go 1.22+, ไม่ต้องโหลด dependency เพิ่ม)
```powershell
go test ./...
go build -ldflags="-H=windowsgui -s -w" -o bin\lanbeam.exe .\cmd\lanbeam
```

### 2. Android App (Android SDK compileSdk 36)
สร้างไฟล์ `android\local.properties` ชี้ไปยัง Android SDK ของเครื่องคุณ เช่น:
```properties
sdk.dir=C\:\\Users\\<YourUser>\\AppData\\Local\\Android\\Sdk
```
จากนั้น build ด้วย Gradle:
```powershell
cd android
.\gradlew.bat assembleDebug
# ไฟล์ APK จะอยู่ที่ android\app\build\outputs\apk\debug\app-debug.apk
```

## วิธีใช้งานครั้งแรกบน Windows
1. รัน `allow-firewall.bat` (กด Yes ที่ UAC 1 ครั้ง) เพื่อเปิด Windows Firewall สำหรับ `bin\lanbeam.exe` (TCP `8765` + UDP `47891`)
2. ดับเบิลคลิก `bin\lanbeam.exe` เพื่อเปิดโปรแกรม
3. บนมือถือ Android เลือกไฟล์ในแอป Files / Gallery → กด **แชร์** → เลือก **LanBeam** → กด **ส่งเข้า PC ทันที** (หรือสแกน QR Code จากหน้าต่างโปรแกรมบน PC)
