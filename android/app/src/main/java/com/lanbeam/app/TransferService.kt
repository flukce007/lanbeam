package com.lanbeam.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.MediaScannerConnection
import android.net.Uri
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Environment
import android.os.IBinder
import android.os.PowerManager
import android.provider.DocumentsContract
import android.provider.MediaStore
import android.provider.OpenableColumns
import android.util.Log
import android.webkit.MimeTypeMap
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.nio.ByteBuffer
import java.security.MessageDigest
import java.util.ArrayDeque
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference

data class PendingPermanentItem(
    val uri: Uri,
    val displayName: String,
    val size: Long,
    val sha256: String,
    val reason: String
)

data class TransferState(
    val active: Boolean = false,
    val scanning: Boolean = false,
    val totalFiles: Int = 0,
    val currentIndex: Int = 0,
    val completedFiles: Int = 0,
    val skippedFiles: Int = 0,
    val failedFiles: Int = 0,
    val trashedFiles: Int = 0,
    val permanentlyDeletedFiles: Int = 0,
    val keptFilteredFiles: Int = 0,
    val trashFullKeptFiles: Int = 0,
    val currentFileName: String = "",
    val fileBytesSent: Long = 0,
    val fileTotalBytes: Long = 0,
    val speedBps: Long = 0,
    val resumed: Boolean = false,
    val parallel: Boolean = false,
    val retries: Int = 0,
    val statusText: String = "พร้อมส่งไฟล์",
    val errorText: String = "",
    val doneAll: Boolean = false,
    val pendingMediaStoreTrashUris: List<Uri> = emptyList(),
    val pendingPermanentItems: List<PendingPermanentItem> = emptyList()
)

object TransferStateBus {
    @Volatile
    var current: TransferState = TransferState()
        private set

    private val listeners = CopyOnWriteArraySet<(TransferState) -> Unit>()

    fun update(state: TransferState) {
        current = state
        for (l in listeners) {
            try { l(state) } catch (_: Exception) {}
        }
    }

    fun addListener(l: (TransferState) -> Unit) {
        listeners.add(l)
        l(current)
    }

    fun removeListener(l: (TransferState) -> Unit) {
        listeners.remove(l)
    }
}

class TransferService : Service() {
    companion object {
        private const val TAG = "LanBeamTransfer"
        private const val CHANNEL_ID = "lanbeam_transfer_bg_v2"
        private const val NOTIF_ID = 4789
        const val ACTION_START = "com.lanbeam.app.START"
        const val ACTION_CANCEL = "com.lanbeam.app.CANCEL"
        const val ACTION_DOWNLOAD_OUTBOX = "com.lanbeam.app.DOWNLOAD_OUTBOX"

        const val EXTRA_URIS = "uris"
        const val EXTRA_TREE_URI = "tree_uri"
        const val EXTRA_SKIP_EXISTING = "skip_existing"
        const val EXTRA_DELETE_AFTER_SEND = "delete_after_send"
        const val EXTRA_ALLOW_PERMANENT_FALLBACK = "allow_permanent_fallback"
        const val EXTRA_FILTER_JSON = "filter_json"
        const val EXTRA_HOST = "host"
        const val EXTRA_PORT = "port"
        const val EXTRA_BASE_URL = "base_url"
        const val EXTRA_AUTH_TOKEN = "auth_token"

        const val EXTRA_OUTBOX_ID = "outbox_id"
        const val EXTRA_OUTBOX_NAME = "outbox_name"
        const val EXTRA_OUTBOX_SIZE = "outbox_size"

        private const val DEFAULT_CHUNK_SIZE = 4 * 1024 * 1024 // 4 MiB for small files
        private const val PARALLEL_THRESHOLD = 16L * 1024 * 1024 // >= 16 MiB -> multi-stream parallel
        private const val LARGE_CHUNK_SIZE = 16 * 1024 * 1024 // 16 MiB adaptive chunk
        private const val MED_CHUNK_SIZE = 8 * 1024 * 1024 // 8 MiB adaptive chunk
        private const val IO_BUF_SIZE = 512 * 1024 // 512 KiB high-speed IO buffer
        private const val MAX_PARALLEL_STREAMS = 4
        private const val MAX_PARALLEL_SMALL_FILES = 3
        private const val MAX_RETRIES = 15
    }

    private data class TransferItem(
        val uri: Uri,
        val name: String,
        val size: Long,
        val lastModified: Long,
        val subDir: String
    )

    private data class UploadResult(
        val skipped: Boolean,
        val verified: Boolean,
        val sha256: String
    )

    private data class ByteRange(val start: Long, val end: Long)

    private val cancelled = AtomicBoolean(false)
    private val activeConn = AtomicReference<HttpURLConnection?>(null)
    private var workerThread: Thread? = null
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onTaskRemoved(rootIntent: Intent?) {
        // Keep transferring in the background even if the user minimizes or swipes the UI card away!
        Log.i(TAG, "onTaskRemoved while active=${TransferStateBus.current.active}; keeping foreground transfer alive")
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        Log.w(TAG, "Foreground service timeout reached (type=$fgsType); pausing cleanly")
        cancelled.set(true)
        stopSelf()
    }

    override fun onCreate() {
        super.onCreate()
        // Allow multiple persistent keep-alive connections per host for parallel streams!
        System.setProperty("http.keepAlive", "true")
        System.setProperty("http.maxConnections", "12")
        ensureNotificationChannel()
    }

    private fun resolveBaseUrl(intent: Intent): String {
        val explicit = intent.getStringExtra(EXTRA_BASE_URL)?.trim()?.trimEnd('/')
        if (!explicit.isNullOrBlank()) return explicit
        val host = intent.getStringExtra(EXTRA_HOST)?.trim() ?: return ""
        val port = intent.getIntExtra(EXTRA_PORT, 8765)
        return if (host.startsWith("http://", true) || host.startsWith("https://", true)) {
            host.trimEnd('/')
        } else {
            "http://$host:$port"
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_CANCEL) {
            cancelled.set(true)
            try { activeConn.getAndSet(null)?.disconnect() } catch (_: Exception) {}
            workerThread?.interrupt()
            TransferStateBus.update(
                TransferStateBus.current.copy(
                    active = false,
                    scanning = false,
                    statusText = "ยกเลิกการทำงานแล้ว"
                )
            )
            stopSelf()
            return START_NOT_STICKY
        }

        if (intent == null) {
            if (!TransferStateBus.current.active) stopSelf()
            return START_NOT_STICKY
        }

        val baseUrl = resolveBaseUrl(intent)
        val authToken = intent.getStringExtra(EXTRA_AUTH_TOKEN)?.trim() ?: ""
        if (baseUrl.isBlank()) {
            if (!TransferStateBus.current.active) stopSelf()
            return START_NOT_STICKY
        }

        if (intent.action == ACTION_DOWNLOAD_OUTBOX) {
            val itemId = intent.getStringExtra(EXTRA_OUTBOX_ID) ?: return START_NOT_STICKY
            val itemName = intent.getStringExtra(EXTRA_OUTBOX_NAME) ?: "file.bin"
            val itemSize = intent.getLongExtra(EXTRA_OUTBOX_SIZE, 0L)
            startDownloadWorker(baseUrl, authToken, itemId, itemName, itemSize)
            return START_NOT_STICKY
        }

        val skipExisting = intent.getBooleanExtra(EXTRA_SKIP_EXISTING, false)
        val deleteAfterSend = intent.getBooleanExtra(EXTRA_DELETE_AFTER_SEND, false)
        val allowPermanentFallback = intent.getBooleanExtra(EXTRA_ALLOW_PERMANENT_FALLBACK, false)
        val deleteFilter = DeleteFilter.fromJsonString(intent.getStringExtra(EXTRA_FILTER_JSON))

        @Suppress("DEPRECATION")
        val treeUri = intent.getParcelableExtra<Uri>(EXTRA_TREE_URI)
        @Suppress("DEPRECATION")
        val uris = intent.getParcelableArrayListExtra<Uri>(EXTRA_URIS)

        if (treeUri == null && uris.isNullOrEmpty()) {
            stopSelf()
            return START_NOT_STICKY
        }

        cancelled.set(false)
        val labelHost = Uri.parse(baseUrl).host ?: baseUrl
        val startMsg = "กำลังตรวจสอบการเชื่อมต่อ $labelHost..."
        TransferStateBus.update(
            TransferState(
                active = true,
                scanning = true,
                statusText = startMsg
            )
        )
        startForegroundWithNotif(startMsg, 0, 100, true)
        acquireLocks()

        workerThread?.interrupt()
        workerThread = Thread {
            try {
                // Fast pre-flight reachability check (2.8s) + automatic failover to EasyTier Remote if LAN is unreachable
                var effectiveBaseUrl = baseUrl
                var effectiveToken = authToken
                val (reachable, pingReason) = LanDiscovery.pingEndpoint(effectiveBaseUrl, effectiveToken, timeoutMs = 2800)
                if (cancelled.get()) return@Thread

                if (!reachable) {
                    val rem = KnownDeviceStore.loadRemoteProfile(this)
                    var remBase = rem.resolvedBaseUrl()
                    var remProvider = rem.remoteProvider.ifBlank { "Cloudflare" }
                    var failedOver = false

                    // Try E2E-encrypted Auto-Sync beacon first to resolve PC's latest Cloudflare Tunnel URL automatically!
                    if (rem.canAutoSync) {
                        TransferStateBus.update(
                            TransferState(
                                active = true,
                                scanning = true,
                                statusText = "ติดต่อ LAN ไม่ได้ — กำลังซิงก์ลิงก์ Tunnel ล่าสุดจาก PC อัตโนมัติ..."
                            )
                        )
                        val beacon = RemoteBeacon.resolveLatest(rem.pairedDeviceId, rem.remoteToken, timeoutMs = 4500)
                        if (cancelled.get()) return@Thread
                        if (beacon != null && beacon.url.isNotBlank()) {
                            remBase = beacon.url.trimEnd('/')
                            remProvider = beacon.provider.ifBlank { "Cloudflare" }
                            KnownDeviceStore.saveRemoteProfile(this, rem.copy(remoteHostOrUrl = remBase, remoteProvider = remProvider))
                        }
                    }

                    if (rem.hasRemote && remBase.isNotBlank() && remBase != effectiveBaseUrl) {
                        TransferStateBus.update(
                            TransferState(
                                active = true,
                                scanning = true,
                                statusText = "กำลังเชื่อม Remote ($remProvider) อัตโนมัติ..."
                            )
                        )
                        val (remOk, _) = LanDiscovery.pingEndpoint(remBase, rem.remoteToken, timeoutMs = 4500)
                        if (cancelled.get()) return@Thread
                        if (remOk) {
                            effectiveBaseUrl = remBase
                            effectiveToken = rem.remoteToken
                            failedOver = true
                        }
                    }
                    if (!failedOver) {
                        val remHint = if (rem.canAutoSync) {
                            "ติดต่อ PC ไม่ได้ทั้ง LAN และ Remote — ตรวจสอบว่าเปิด LanBeam และกด \"🌐 เปิด Tunnel นอกบ้าน\" บน PC แล้วหรือยัง ($pingReason)"
                        } else {
                            "ติดต่อ $labelHost ไม่ได้ (คนละวง Wi-Fi) — เปิดแอปตอนอยู่ Wi-Fi บ้าน 1 ครั้งเพื่อ Auto-Pair หรือกดปุ่ม \"🌐 Remote\" เพื่อวางลิงก์จับคู่ ($pingReason)"
                        }
                        TransferStateBus.update(
                            TransferState(
                                active = false,
                                scanning = false,
                                statusText = "เชื่อมต่อ PC ไม่ได้ (อยู่คนละเครือข่าย)",
                                errorText = remHint
                            )
                        )
                        updateNotification("เชื่อมต่อ PC ไม่ได้ — แตะดูวิธีแก้ไข", 0, 0, false)
                        return@Thread
                    }
                }

                val items = if (treeUri != null) {
                    scanFolderTree(treeUri)
                } else {
                    (uris ?: emptyList()).map { resolveSingleUri(it) }
                }
                if (cancelled.get()) return@Thread
                if (items.isEmpty()) {
                    TransferStateBus.update(
                        TransferState(
                            active = false,
                            statusText = "ไม่พบไฟล์ในโฟลเดอร์ที่เลือก",
                            errorText = "โฟลเดอร์นี้ไม่มีไฟล์ให้ส่ง"
                        )
                    )
                    updateNotification("ไม่พบไฟล์ในโฟลเดอร์ที่เลือก", 0, 0, false)
                    return@Thread
                }
                runBatchUpload(
                    baseUrl = effectiveBaseUrl,
                    authToken = effectiveToken,
                    items = items,
                    skipExisting = skipExisting,
                    deleteAfterSend = deleteAfterSend,
                    allowPermanentFallback = allowPermanentFallback,
                    filter = deleteFilter
                )
            } finally {
                activeConn.set(null)
                releaseLocks()
                stopForeground(STOP_FOREGROUND_DETACH)
                stopSelf()
            }
        }.apply {
            name = "LanBeamUploader"
            start()
        }

        return START_NOT_STICKY
    }

    private fun startForegroundWithNotif(msg: String, progress: Int, max: Int, indet: Boolean) {
        val notif = buildNotification(msg, progress, max, indet)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        } else {
            startForeground(NOTIF_ID, notif)
        }
    }

    private fun startDownloadWorker(baseUrl: String, authToken: String, itemId: String, itemName: String, expectedSize: Long) {
        cancelled.set(false)
        startForegroundWithNotif("กำลังรับ $itemName จาก PC...", 0, 100, false)
        acquireLocks()

        workerThread?.interrupt()
        workerThread = Thread {
            try {
                runOutboxDownload(baseUrl, authToken, itemId, itemName, expectedSize)
            } finally {
                releaseLocks()
                stopForeground(STOP_FOREGROUND_DETACH)
                stopSelf()
            }
        }.apply {
            name = "LanBeamDownloader"
            start()
        }
    }

    private fun runOutboxDownload(baseUrl: String, authToken: String, itemId: String, itemName: String, expectedSize: Long) {
        val destDir = File(
            Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS),
            "LanBeam"
        )
        if (!destDir.exists()) destDir.mkdirs()

        val safeName = itemName.replace(Regex("[/\\\\:*?\"<>|]"), "_").ifBlank { "file_${System.currentTimeMillis()}" }
        var finalFile = File(destDir, safeName)
        if (finalFile.exists()) {
            val base = finalFile.nameWithoutExtension
            val ext = finalFile.extension
            val suffix = if (ext.isNotEmpty()) ".$ext" else ""
            var n = 1
            while (finalFile.exists()) {
                finalFile = File(destDir, "$base ($n)$suffix")
                n++
            }
        }
        val partFile = File(destDir, ".lanbeam_dl_${itemId}.part")

        var totalSize = expectedSize
        var downloaded = 0L
        val md = MessageDigest.getInstance("SHA-256")
        val buf = ByteArray(IO_BUF_SIZE)
        var lastUi = 0L
        var lastNotif = 0L
        var windowStart = System.nanoTime()
        var windowBytes = 0L

        TransferStateBus.update(
            TransferState(
                active = true,
                totalFiles = 1,
                currentIndex = 1,
                currentFileName = "รับจาก PC: $itemName",
                fileTotalBytes = totalSize,
                statusText = "กำลังเชื่อมต่อ PC เพื่อดาวน์โหลด..."
            )
        )

        try {
            val conn = (URL("$baseUrl/api/outbox/$itemId").openConnection() as HttpURLConnection).apply {
                requestMethod = "GET"
                connectTimeout = 8000
                readTimeout = 30000
                setRequestProperty("Connection", "keep-alive")
                if (authToken.isNotBlank()) setRequestProperty("X-LanBeam-Token", authToken)
            }
            val code = conn.responseCode
            if (code !in 200..299) {
                drainQuietly(conn.errorStream)
                throw IOException("HTTP $code จาก PC")
            }
            val cl = conn.contentLengthLong
            if (cl > 0) totalSize = cl

            FileOutputStream(partFile).use { fos ->
                conn.inputStream.use { ins ->
                    while (true) {
                        if (cancelled.get()) {
                            partFile.delete()
                            return
                        }
                        val n = ins.read(buf)
                        if (n <= 0) break
                        fos.write(buf, 0, n)
                        md.update(buf, 0, n)
                        downloaded += n
                        windowBytes += n

                        val now = System.currentTimeMillis()
                        if (now - lastUi > 180) {
                            lastUi = now
                            val dtSec = ((System.nanoTime() - windowStart) / 1e9).coerceAtLeast(0.05)
                            val bps = (windowBytes / dtSec).toLong()
                            if (dtSec >= 1.5) {
                                windowStart = System.nanoTime()
                                windowBytes = 0L
                            }
                            val pct = if (totalSize > 0) ((downloaded * 100L) / totalSize).toInt().coerceIn(0, 100) else 0
                            TransferStateBus.update(
                                TransferState(
                                    active = true,
                                    totalFiles = 1,
                                    currentIndex = 1,
                                    currentFileName = "รับจาก PC: $itemName",
                                    fileBytesSent = downloaded,
                                    fileTotalBytes = totalSize,
                                    speedBps = bps,
                                    statusText = "กำลังรับจาก PC • $pct% • ${formatSpeed(bps)}"
                                )
                            )
                            if (now - lastNotif > 500) {
                                lastNotif = now
                                updateNotification("รับจาก PC: $itemName • $pct%", pct, 100, false)
                            }
                        }
                    }
                }
                fos.fd.sync()
            }

            if (totalSize > 0 && downloaded != totalSize) {
                partFile.delete()
                throw IOException("ไฟล์ไม่สมบูรณ์ ($downloaded/$totalSize bytes)")
            }
            if (!partFile.renameTo(finalFile)) {
                partFile.copyTo(finalFile, overwrite = true)
                partFile.delete()
            }
            MediaScannerConnection.scanFile(this, arrayOf(finalFile.absolutePath), null, null)

            val shaHex = bytesToHex(md.digest())
            var pcActionMsg = ""
            try {
                val body = JSONObject().apply {
                    put("receivedBytes", downloaded)
                    put("sha256", shaHex)
                }.toString()
                val confirm = postJsonWithRetry("$baseUrl/api/outbox/$itemId/confirm-downloaded", body, authToken)
                val outcome = confirm.optString("outcome", "")
                val msg = confirm.optString("message", "")
                pcActionMsg = when (outcome) {
                    "trashed" -> "\n🗑️ PC ย้ายต้นทางลงถังขยะ Windows แล้ว (SHA-256 ✓)"
                    "deleted_permanently" -> "\n🔥 PC ลบต้นทางถาวรแล้ว (SHA-256 ✓)"
                    "kept_by_filter" -> "\n🛡️ PC เก็บต้นทางไว้ตามฟิลเตอร์"
                    "trash_full_pending" -> "\n⚠️ ถังขยะบน PC เต็ม — PC เก็บต้นทางไว้รอยืนยัน ($msg)"
                    else -> "\n✓ ตรวจ SHA-256 ตรงกัน 100%"
                }
            } catch (e: Exception) {
                Log.w(TAG, "Confirm downloaded warning: ${e.message}")
            }

            TransferStateBus.update(
                TransferState(
                    active = false,
                    totalFiles = 1,
                    currentIndex = 1,
                    completedFiles = 1,
                    currentFileName = finalFile.name,
                    fileBytesSent = downloaded,
                    fileTotalBytes = downloaded,
                    doneAll = true,
                    statusText = "รับเสร็จแล้ว: Download/LanBeam/${finalFile.name}$pcActionMsg"
                )
            )
            updateNotification("รับไฟล์เสร็จแล้ว: ${finalFile.name} ✓", 100, 100, false)
        } catch (e: Exception) {
            if (partFile.exists()) partFile.delete()
            TransferStateBus.update(
                TransferState(
                    active = false,
                    totalFiles = 1,
                    currentIndex = 1,
                    currentFileName = itemName,
                    statusText = "รับไฟล์จาก PC ไม่สำเร็จ",
                    errorText = e.message ?: e.javaClass.simpleName
                )
            )
            updateNotification("รับไฟล์ไม่สำเร็จ: $itemName", 0, 0, false)
        }
    }

    private fun acquireLocks() {
        try {
            if (wakeLock?.isHeld != true) {
                val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
                wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "LanBeam::TransferWakeLock").apply {
                    setReferenceCounted(false)
                    acquire(6 * 60 * 60 * 1000L)
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "WakeLock failed: ${e.message}")
        }
        try {
            if (wifiLock?.isHeld != true) {
                val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
                val mode = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                    WifiManager.WIFI_MODE_FULL_LOW_LATENCY
                } else {
                    @Suppress("DEPRECATION")
                    WifiManager.WIFI_MODE_FULL_HIGH_PERF
                }
                wifiLock = wm.createWifiLock(mode, "LanBeam::WifiLock").apply {
                    setReferenceCounted(false)
                    acquire()
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "WifiLock failed: ${e.message}")
        }
    }

    private fun releaseLocks() {
        try { if (wakeLock?.isHeld == true) wakeLock?.release() } catch (_: Exception) {}
        try { if (wifiLock?.isHeld == true) wifiLock?.release() } catch (_: Exception) {}
    }

    private fun resolveSingleUri(uri: Uri): TransferItem {
        var name = "file_${System.currentTimeMillis()}"
        var size = -1L
        var lastMod = 0L
        var mimeType: String? = null
        try {
            mimeType = contentResolver.getType(uri)
        } catch (_: Exception) {}

        try {
            contentResolver.query(
                uri,
                arrayOf(
                    OpenableColumns.DISPLAY_NAME,
                    OpenableColumns.SIZE,
                    DocumentsContract.Document.COLUMN_LAST_MODIFIED,
                    MediaStore.MediaColumns.DATE_MODIFIED,
                    MediaStore.MediaColumns.MIME_TYPE
                ),
                null, null, null
            )?.use { c ->
                if (c.moveToFirst()) {
                    val nIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    val sIdx = c.getColumnIndex(OpenableColumns.SIZE)
                    val dIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_LAST_MODIFIED)
                    val mIdx = c.getColumnIndex(MediaStore.MediaColumns.DATE_MODIFIED)
                    val mtIdx = c.getColumnIndex(MediaStore.MediaColumns.MIME_TYPE)
                    if (nIdx >= 0 && !c.isNull(nIdx)) name = c.getString(nIdx)
                    if (sIdx >= 0 && !c.isNull(sIdx)) size = c.getLong(sIdx)
                    if (dIdx >= 0 && !c.isNull(dIdx)) lastMod = c.getLong(dIdx)
                    if (lastMod == 0L && mIdx >= 0 && !c.isNull(mIdx)) lastMod = c.getLong(mIdx) * 1000L
                    if (mimeType.isNullOrBlank() && mtIdx >= 0 && !c.isNull(mtIdx)) mimeType = c.getString(mtIdx)
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "Query metadata failed: ${e.message}")
        }

        if (size < 0L) {
            try {
                contentResolver.openAssetFileDescriptor(uri, "r")?.use { afd ->
                    if (afd.length >= 0) size = afd.length
                }
            } catch (_: Exception) {}
        }

        name = ensureFileExtension(name, mimeType, uri)
        return TransferItem(uri, name, size.coerceAtLeast(0L), lastMod, "")
    }

    private fun ensureFileExtension(rawName: String, mimeType: String?, uri: Uri): String {
        val trimmed = rawName.trim().ifBlank { "file_${System.currentTimeMillis()}" }
        val dotIdx = trimmed.lastIndexOf('.')
        if (dotIdx > 0 && dotIdx < trimmed.length - 1) {
            val existingExt = trimmed.substring(dotIdx + 1)
            if (existingExt.length in 1..6 && existingExt.all { it.isLetterOrDigit() }) {
                return trimmed
            }
        }
        var ext: String? = null
        if (!mimeType.isNullOrBlank() && mimeType != "*/*" && mimeType != "application/octet-stream") {
            ext = when (mimeType.lowercase()) {
                "image/jpeg", "image/jpg" -> "jpg"
                "image/png" -> "png"
                "image/webp" -> "webp"
                "image/gif" -> "gif"
                "image/heic" -> "heic"
                "image/heif" -> "heif"
                "video/mp4" -> "mp4"
                "video/quicktime" -> "mov"
                "video/x-matroska" -> "mkv"
                "video/webm" -> "webm"
                "audio/mpeg" -> "mp3"
                "audio/mp4" -> "m4a"
                "application/pdf" -> "pdf"
                else -> MimeTypeMap.getSingleton().getExtensionFromMimeType(mimeType)
            }
        }
        if (ext.isNullOrBlank()) ext = sniffExtensionFromMagicBytes(uri)
        return if (!ext.isNullOrBlank()) "$trimmed.$ext" else trimmed
    }

    private fun sniffExtensionFromMagicBytes(uri: Uri): String? {
        try {
            contentResolver.openInputStream(uri)?.use { ins ->
                val hdr = ByteArray(16)
                val n = ins.read(hdr)
                if (n < 4) return null
                if (hdr[0] == 0xFF.toByte() && hdr[1] == 0xD8.toByte() && hdr[2] == 0xFF.toByte()) return "jpg"
                if (n >= 8 && hdr[0] == 0x89.toByte() && hdr[1] == 0x50.toByte() && hdr[2] == 0x4E.toByte() && hdr[3] == 0x47.toByte()) return "png"
                if (n >= 6 && hdr[0] == 'G'.code.toByte() && hdr[1] == 'I'.code.toByte() && hdr[2] == 'F'.code.toByte()) return "gif"
                if (n >= 12 &&
                    hdr[0] == 'R'.code.toByte() && hdr[1] == 'I'.code.toByte() && hdr[2] == 'F'.code.toByte() && hdr[3] == 'F'.code.toByte() &&
                    hdr[8] == 'W'.code.toByte() && hdr[9] == 'E'.code.toByte() && hdr[10] == 'B'.code.toByte() && hdr[11] == 'P'.code.toByte()
                ) return "webp"
                if (n >= 12 && hdr[4] == 'f'.code.toByte() && hdr[5] == 't'.code.toByte() && hdr[6] == 'y'.code.toByte() && hdr[7] == 'p'.code.toByte()) {
                    val brand = String(hdr, 8, 4, Charsets.US_ASCII).lowercase()
                    return when {
                        brand.startsWith("hei") || brand == "mif1" -> "heic"
                        brand == "qt  " -> "mov"
                        else -> "mp4"
                    }
                }
                if (n >= 4 && hdr[0] == '%'.code.toByte() && hdr[1] == 'P'.code.toByte() && hdr[2] == 'D'.code.toByte() && hdr[3] == 'F'.code.toByte()) return "pdf"
            }
        } catch (_: Exception) {}
        return null
    }

    private fun scanFolderTree(treeUri: Uri): List<TransferItem> {
        val rootDocId = DocumentsContract.getTreeDocumentId(treeUri)
        var rootName = rootDocId.substringAfterLast('/').substringAfterLast(':').ifBlank { "Folder" }
        try {
            val rootDocUri = DocumentsContract.buildDocumentUriUsingTree(treeUri, rootDocId)
            contentResolver.query(rootDocUri, arrayOf(DocumentsContract.Document.COLUMN_DISPLAY_NAME), null, null, null)?.use { c ->
                if (c.moveToFirst() && !c.isNull(0)) {
                    val n = c.getString(0)
                    if (!n.isNullOrBlank()) rootName = n
                }
            }
        } catch (_: Exception) {}

        val out = ArrayList<TransferItem>(256)
        val queue = ArrayDeque<Pair<String, String>>()
        queue.add(rootDocId to rootName)

        val projection = arrayOf(
            DocumentsContract.Document.COLUMN_DOCUMENT_ID,
            DocumentsContract.Document.COLUMN_DISPLAY_NAME,
            DocumentsContract.Document.COLUMN_MIME_TYPE,
            DocumentsContract.Document.COLUMN_SIZE,
            DocumentsContract.Document.COLUMN_LAST_MODIFIED
        )

        var lastUpdate = 0L
        TransferStateBus.update(TransferState(active = true, scanning = true, statusText = "กำลังสแกนโฟลเดอร์ \"$rootName\"..."))

        while (queue.isNotEmpty() && !cancelled.get()) {
            val (dirDocId, relDir) = queue.removeFirst()
            val childrenUri = DocumentsContract.buildChildDocumentsUriUsingTree(treeUri, dirDocId)
            try {
                contentResolver.query(childrenUri, projection, null, null, null)?.use { c ->
                    val idIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_DOCUMENT_ID)
                    val nameIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_DISPLAY_NAME)
                    val mimeIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_MIME_TYPE)
                    val sizeIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_SIZE)
                    val modIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_LAST_MODIFIED)

                    while (c.moveToNext() && !cancelled.get()) {
                        if (idIdx < 0 || c.isNull(idIdx)) continue
                        val childId = c.getString(idIdx)
                        val name = if (nameIdx >= 0 && !c.isNull(nameIdx)) c.getString(nameIdx) else "unnamed"
                        val mime = if (mimeIdx >= 0 && !c.isNull(mimeIdx)) c.getString(mimeIdx) else ""
                        if (mime == DocumentsContract.Document.MIME_TYPE_DIR) {
                            queue.add(childId to "$relDir/$name")
                        } else {
                            val size = if (sizeIdx >= 0 && !c.isNull(sizeIdx)) c.getLong(sizeIdx).coerceAtLeast(0L) else 0L
                            val lastMod = if (modIdx >= 0 && !c.isNull(modIdx)) c.getLong(modIdx) else 0L
                            val fileUri = DocumentsContract.buildDocumentUriUsingTree(treeUri, childId)
                            out.add(TransferItem(fileUri, name, size, lastMod, relDir))

                            val now = System.currentTimeMillis()
                            if (now - lastUpdate > 200) {
                                lastUpdate = now
                                TransferStateBus.update(
                                    TransferState(
                                        active = true,
                                        scanning = true,
                                        totalFiles = out.size,
                                        statusText = "กำลังสแกนโฟลเดอร์ \"$rootName\"... พบ ${out.size} ไฟล์"
                                    )
                                )
                                updateNotification("กำลังสแกนโฟลเดอร์... พบ ${out.size} ไฟล์", 0, 100, true)
                            }
                        }
                    }
                }
            } catch (e: Exception) {
                Log.w(TAG, "Error scanning $relDir: ${e.message}")
            }
        }
        return out
    }

    private class BatchStats {
        val lock = Any()
        var completed = 0
        var skipped = 0
        var failed = 0
        var trashed = 0
        var permDeleted = 0
        var keptFiltered = 0
        var trashFullKept = 0
        val pendingMediaTrash = ArrayList<Uri>()
        val pendingPermList = ArrayList<PendingPermanentItem>()
        var lastNotifTime = 0L
    }

    private fun runBatchUpload(
        baseUrl: String,
        authToken: String,
        items: List<TransferItem>,
        skipExisting: Boolean,
        deleteAfterSend: Boolean,
        allowPermanentFallback: Boolean,
        filter: DeleteFilter
    ) {
        val stats = BatchStats()
        val smallItems = items.filter { it.size < PARALLEL_THRESHOLD }
        val largeItems = items.filter { it.size >= PARALLEL_THRESHOLD }
        val fatalErr = AtomicReference<Exception?>(null)
        val batchBytesTransferred = AtomicLong(0L)
        val batchStartNs = System.nanoTime()

        fun handlePostUpload(item: TransferItem, displayName: String, res: UploadResult) {
            synchronized(stats.lock) {
                stats.completed++
                if (res.skipped) {
                    stats.skipped++
                } else if (deleteAfterSend && res.verified) {
                    val decision = filter.evaluate(item.name, item.subDir, item.size, item.uri.toString())
                    if (!decision.allowDelete) {
                        stats.keptFiltered++
                    } else {
                        val trashRes = TrashManager.trashOrDeleteSource(
                            ctx = this,
                            uri = item.uri,
                            displayName = item.name,
                            sizeBytes = item.size,
                            sha256 = res.sha256,
                            allowPermanentFallback = allowPermanentFallback
                        )
                        when (trashRes.outcome) {
                            TrashOutcome.TRASHED -> stats.trashed++
                            TrashOutcome.DELETED_PERMANENTLY -> stats.permDeleted++
                            TrashOutcome.NEEDS_MEDIASTORE_TRASH -> trashRes.mediaStoreUri?.let { stats.pendingMediaTrash.add(it) }
                            TrashOutcome.TRASH_FULL_KEPT, TrashOutcome.FAILED -> {
                                stats.trashFullKept++
                                stats.pendingPermList.add(
                                    PendingPermanentItem(item.uri, displayName, item.size, res.sha256, trashRes.message)
                                )
                            }
                        }
                    }
                }
                val now = System.currentTimeMillis()
                if (now - stats.lastNotifTime > 200 || stats.completed == items.size) {
                    stats.lastNotifTime = now
                    val dt = ((System.nanoTime() - batchStartNs) / 1e9).coerceAtLeast(0.05)
                    val bps = (batchBytesTransferred.get() / dt).toLong()
                    val overallPct = ((stats.completed * 100L) / items.size).toInt().coerceIn(0, 100)
                    val skipNote = if (stats.skipped > 0) " • ข้าม ${stats.skipped}" else ""
                    TransferStateBus.update(
                        TransferState(
                            active = true,
                            totalFiles = items.size,
                            currentIndex = stats.completed,
                            completedFiles = stats.completed,
                            skippedFiles = stats.skipped,
                            failedFiles = stats.failed,
                            trashedFiles = stats.trashed,
                            permanentlyDeletedFiles = stats.permDeleted,
                            keptFilteredFiles = stats.keptFiltered,
                            trashFullKeptFiles = stats.trashFullKept,
                            currentFileName = displayName,
                            fileBytesSent = item.size,
                            fileTotalBytes = item.size,
                            speedBps = bps,
                            parallel = smallItems.size > 1,
                            statusText = "⚡ ส่งขนาน (${stats.completed}/${items.size})$skipNote • ${formatSpeed(bps)}"
                        )
                    )
                    updateNotification("(${stats.completed}/${items.size}) ${item.name} • ${formatSpeed(bps)}", overallPct, 100, false)
                }
            }
        }

        // Phase 1: Parallel Multi-File upload (up to 3 concurrent files) for all small/medium files (< 16 MiB)
        if (smallItems.isNotEmpty() && !cancelled.get() && fatalErr.get() == null) {
            val workerCount = minOf(MAX_PARALLEL_SMALL_FILES, smallItems.size)
            val nextIdx = AtomicInteger(0)
            val pool = Executors.newFixedThreadPool(workerCount)
            val futures = (0 until workerCount).map {
                pool.submit {
                    while (!cancelled.get() && fatalErr.get() == null) {
                        val i = nextIdx.getAndIncrement()
                        if (i >= smallItems.size) break
                        val item = smallItems[i]
                        val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name
                        try {
                            val res = uploadOneFile(
                                baseUrl = baseUrl,
                                authToken = authToken,
                                item = item,
                                fileNum = synchronized(stats.lock) { stats.completed + 1 },
                                totalFiles = items.size,
                                stats = stats,
                                skipExisting = skipExisting,
                                batchBytes = batchBytesTransferred,
                                emitPerChunkUi = smallItems.size == 1
                            )
                            handlePostUpload(item, displayName, res)
                        } catch (e: FileReadException) {
                            synchronized(stats.lock) { stats.failed++ }
                            Log.w(TAG, "Skipping unreadable file $displayName: ${e.message}")
                        } catch (e: Exception) {
                            fatalErr.compareAndSet(null, e)
                            break
                        }
                    }
                }
            }
            for (f in futures) {
                try { f.get() } catch (_: Exception) {}
            }
            pool.shutdownNow()
        }

        // Phase 2: Parallel Multi-Stream upload (4 concurrent TCP streams per file) for large files (>= 16 MiB)
        for (item in largeItems) {
            if (cancelled.get() || fatalErr.get() != null) break
            val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name
            val fileNum = synchronized(stats.lock) { stats.completed + 1 }
            try {
                val res = uploadOneFile(
                    baseUrl = baseUrl,
                    authToken = authToken,
                    item = item,
                    fileNum = fileNum,
                    totalFiles = items.size,
                    stats = stats,
                    skipExisting = skipExisting,
                    batchBytes = batchBytesTransferred,
                    emitPerChunkUi = true
                )
                handlePostUpload(item, displayName, res)
            } catch (e: FileReadException) {
                synchronized(stats.lock) { stats.failed++ }
                Log.w(TAG, "Skipping unreadable file $displayName: ${e.message}")
            } catch (e: Exception) {
                fatalErr.compareAndSet(null, e)
                break
            }
        }

        if (cancelled.get()) return

        val err = fatalErr.get()
        if (err != null) {
            if (err is InsufficientStorageException) {
                val msg = "พื้นที่ไดรฟ์ปลายทางบน PC ไม่พอ! (เหลือ ${formatBytes(err.freeBytes)})"
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = items.size,
                        currentIndex = stats.completed,
                        completedFiles = stats.completed,
                        skippedFiles = stats.skipped,
                        failedFiles = stats.failed,
                        trashedFiles = stats.trashed,
                        permanentlyDeletedFiles = stats.permDeleted,
                        keptFilteredFiles = stats.keptFiltered,
                        trashFullKeptFiles = stats.trashFullKept,
                        statusText = "หยุดชั่วคราว (เสร็จแล้ว ${stats.completed}/${items.size} ไฟล์)",
                        errorText = msg,
                        pendingMediaStoreTrashUris = stats.pendingMediaTrash.toList(),
                        pendingPermanentItems = stats.pendingPermList.toList()
                    )
                )
                updateNotification("พื้นที่บน PC ไม่พอ (${formatBytes(err.freeBytes)})", 0, 0, false)
            } else {
                val msg = err.message ?: err.javaClass.simpleName
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = items.size,
                        currentIndex = stats.completed,
                        completedFiles = stats.completed,
                        skippedFiles = stats.skipped,
                        failedFiles = stats.failed,
                        trashedFiles = stats.trashed,
                        permanentlyDeletedFiles = stats.permDeleted,
                        keptFilteredFiles = stats.keptFiltered,
                        trashFullKeptFiles = stats.trashFullKept,
                        statusText = "หยุดกลางทาง (${stats.completed}/${items.size} ไฟล์) — กดส่งใหม่เพื่อต่อจากจุดเดิมได้ทันที",
                        errorText = msg,
                        pendingMediaStoreTrashUris = stats.pendingMediaTrash.toList(),
                        pendingPermanentItems = stats.pendingPermList.toList()
                    )
                )
                updateNotification("หยุดที่ ${stats.completed}/${items.size} — แตะเพื่อส่งต่อ", 0, 0, false)
            }
            return
        }

        val summary = buildString {
            append("ส่งเสร็จสมบูรณ์ ${stats.completed - stats.skipped}/${items.size} ไฟล์ (SHA-256 ✓)")
            if (stats.skipped > 0) append(" • ข้ามซ้ำ ${stats.skipped}")
            if (stats.trashed > 0) append("\n🗑️ ย้ายลงถังขยะ LanBeam แล้ว ${stats.trashed} ไฟล์")
            if (stats.permDeleted > 0) append("\n🔥 ลบถาวรแล้ว ${stats.permDeleted} ไฟล์")
            if (stats.keptFiltered > 0) append("\n🛡️ เก็บไว้ตามฟิลเตอร์ ${stats.keptFiltered} ไฟล์")
            if (stats.trashFullKept > 0) append("\n⚠️ ถังขยะเต็ม/ลงถังขยะไม่ได้ (เก็บไว้รอยืนยัน) ${stats.trashFullKept} ไฟล์")
            if (stats.pendingMediaTrash.isNotEmpty()) append("\n🗑️ รอกดย้ายลงถังขยะระบบ ${stats.pendingMediaTrash.size} ไฟล์")
            if (stats.failed > 0) append("\n• อ่านไม่ได้ ${stats.failed} ไฟล์")
        }
        TransferStateBus.update(
            TransferState(
                active = false,
                totalFiles = items.size,
                currentIndex = items.size,
                completedFiles = stats.completed,
                skippedFiles = stats.skipped,
                failedFiles = stats.failed,
                trashedFiles = stats.trashed,
                permanentlyDeletedFiles = stats.permDeleted,
                keptFilteredFiles = stats.keptFiltered,
                trashFullKeptFiles = stats.trashFullKept,
                statusText = summary,
                doneAll = true,
                pendingMediaStoreTrashUris = stats.pendingMediaTrash.toList(),
                pendingPermanentItems = stats.pendingPermList.toList()
            )
        )
        updateNotification("ส่งเสร็จ ${stats.completed - stats.skipped}/${items.size} ไฟล์ ✓", 100, 100, false)
    }

    private class InsufficientStorageException(val freeBytes: Long) : IOException("Insufficient storage")
    private class FileReadException(msg: String) : IOException(msg)

    private fun parseCompletedRanges(arr: JSONArray?): List<ByteRange> {
        if (arr == null) return emptyList()
        val out = ArrayList<ByteRange>(arr.length())
        for (i in 0 until arr.length()) {
            val o = arr.optJSONObject(i) ?: continue
            val s = o.optLong("start", -1L)
            val e = o.optLong("end", -1L)
            if (s >= 0 && e > s) out.add(ByteRange(s, e))
        }
        return out
    }

    private fun isRangeCovered(ranges: List<ByteRange>, start: Long, end: Long): Boolean {
        return ranges.any { it.start <= start && it.end >= end }
    }

    private fun uploadOneFile(
        baseUrl: String,
        authToken: String,
        item: TransferItem,
        fileNum: Int,
        totalFiles: Int,
        stats: BatchStats,
        skipExisting: Boolean,
        batchBytes: AtomicLong,
        emitPerChunkUi: Boolean
    ): UploadResult {
        val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name
        val fingerprint = "${item.subDir}|${item.name}|${item.size}|${item.lastModified}"
        val wantParallel = item.size >= PARALLEL_THRESHOLD
        val reqChunkSize = when {
            item.size >= 64L * 1024 * 1024 -> LARGE_CHUNK_SIZE
            item.size >= 16L * 1024 * 1024 -> MED_CHUNK_SIZE
            else -> DEFAULT_CHUNK_SIZE
        }

        val initJson = JSONObject().apply {
            put("fileName", item.name)
            put("fileSize", item.size)
            put("lastModified", item.lastModified)
            put("fingerprint", fingerprint)
            put("subDir", item.subDir)
            put("skipExisting", skipExisting)
            put("parallel", wantParallel)
            put("chunkSize", reqChunkSize)
            put("source", "${Build.MANUFACTURER} ${Build.MODEL}")
        }

        val initResp = postJsonWithRetry("$baseUrl/api/uploads/init", initJson.toString(), authToken)
        if (initResp.optBoolean("skipped", false)) {
            return UploadResult(skipped = true, verified = false, sha256 = "")
        }
        val uploadId = initResp.getString("uploadId")
        val chunkSize = initResp.optInt("chunkSize", reqChunkSize).coerceAtLeast(1024 * 1024)
        val resumed = initResp.optBoolean("resumed", false)
        val serverParallel = initResp.optBoolean("parallelSupported", false)
        val maxStreams = initResp.optInt("maxStreams", MAX_PARALLEL_STREAMS).coerceIn(1, MAX_PARALLEL_STREAMS)
        val completedRanges = parseCompletedRanges(initResp.optJSONArray("completedRanges"))

        val pfd = try {
            contentResolver.openFileDescriptor(item.uri, "r")
        } catch (e: Exception) {
            throw FileReadException("เปิดอ่านไฟล์ไม่ได้: ${item.name} (${e.message})")
        } ?: throw FileReadException("เปิดอ่านไฟล์ไม่ได้: ${item.name}")

        val finalSha256: String = pfd.use { descriptor ->
            FileInputStream(descriptor.fileDescriptor).use { fis ->
                val channel = fis.channel
                if (wantParallel && serverParallel && item.size > 0L) {
                    uploadFileParallelStreams(
                        baseUrl = baseUrl,
                        authToken = authToken,
                        uploadId = uploadId,
                        item = item,
                        displayName = displayName,
                        channel = channel,
                        chunkSize = chunkSize,
                        maxStreams = maxStreams,
                        completedRanges = completedRanges,
                        resumed = resumed,
                        fileNum = fileNum,
                        totalFiles = totalFiles,
                        stats = stats,
                        batchBytes = batchBytes
                    )
                    if (cancelled.get()) return UploadResult(skipped = false, verified = false, sha256 = "")
                    computeChannelSha256(channel, item.size)
                } else {
                    uploadFileSequential(
                        baseUrl = baseUrl,
                        authToken = authToken,
                        uploadId = uploadId,
                        item = item,
                        displayName = displayName,
                        fis = fis,
                        initialOffset = initResp.optLong("offset", 0L),
                        chunkSize = chunkSize,
                        resumed = resumed,
                        fileNum = fileNum,
                        totalFiles = totalFiles,
                        stats = stats,
                        batchBytes = batchBytes,
                        emitPerChunkUi = emitPerChunkUi
                    )
                }
            }
        }
        if (cancelled.get()) return UploadResult(skipped = false, verified = false, sha256 = "")

        val completeBody = JSONObject().put("sha256", finalSha256).toString()
        val completeResp = postJsonWithRetry("$baseUrl/api/uploads/$uploadId/complete", completeBody, authToken)
        val verified = completeResp.optBoolean("verified", false)
        return UploadResult(skipped = false, verified = verified, sha256 = finalSha256)
    }

    private fun uploadFileParallelStreams(
        baseUrl: String,
        authToken: String,
        uploadId: String,
        item: TransferItem,
        displayName: String,
        channel: java.nio.channels.FileChannel,
        chunkSize: Int,
        maxStreams: Int,
        completedRanges: List<ByteRange>,
        resumed: Boolean,
        fileNum: Int,
        totalFiles: Int,
        stats: BatchStats,
        batchBytes: AtomicLong
    ) {
        val tasks = ArrayList<ByteRange>()
        var preDone = 0L
        var pos = 0L
        while (pos < item.size) {
            val end = minOf(pos + chunkSize.toLong(), item.size)
            if (isRangeCovered(completedRanges, pos, end)) {
                preDone += (end - pos)
            } else {
                tasks.add(ByteRange(pos, end))
            }
            pos = end
        }
        if (tasks.isEmpty()) return

        val nextTask = AtomicInteger(0)
        val fileSentBytes = AtomicLong(preDone)
        val sessionSentBytes = AtomicLong(0L)
        val startNs = System.nanoTime()
        val lastUiMs = AtomicLong(0L)
        val lastNotifMs = AtomicLong(0L)
        val fatalErr = AtomicReference<Exception?>(null)

        val streamCount = minOf(maxStreams, tasks.size)
        val pool = Executors.newFixedThreadPool(streamCount)

        val futures = (0 until streamCount).map {
            pool.submit {
                val localBuf = ByteArray(IO_BUF_SIZE)
                val byteBuf = ByteBuffer.wrap(localBuf)
                while (!cancelled.get() && fatalErr.get() == null) {
                    val idx = nextTask.getAndIncrement()
                    if (idx >= tasks.size) break
                    val range = tasks[idx]
                    val len = (range.end - range.start).toInt()
                    var ok = false
                    var lastErr: Exception? = null

                    for (attempt in 1..MAX_RETRIES) {
                        if (cancelled.get() || fatalErr.get() != null) return@submit
                        try {
                            val conn = (URL("$baseUrl/api/uploads/$uploadId/chunk?offset=${range.start}&parallel=1").openConnection() as HttpURLConnection).apply {
                                requestMethod = "PUT"
                                doOutput = true
                                connectTimeout = 10000
                                readTimeout = 45000
                                setRequestProperty("Content-Type", "application/octet-stream")
                                setRequestProperty("Connection", "keep-alive")
                                if (authToken.isNotBlank()) setRequestProperty("X-LanBeam-Token", authToken)
                                setFixedLengthStreamingMode(len)
                            }

                            conn.outputStream.use { out ->
                                var curPos = range.start
                                var rem = len
                                while (rem > 0) {
                                    if (cancelled.get() || fatalErr.get() != null) {
                                        conn.disconnect()
                                        return@submit
                                    }
                                    val want = minOf(localBuf.size, rem)
                                    byteBuf.clear()
                                    byteBuf.limit(want)
                                    val read = channel.read(byteBuf, curPos)
                                    if (read <= 0) throw IOException("Unexpected EOF at $curPos")
                                    out.write(localBuf, 0, read)
                                    curPos += read
                                    rem -= read

                                    val totalNow = fileSentBytes.addAndGet(read.toLong())
                                    val sessNow = sessionSentBytes.addAndGet(read.toLong())
                                    batchBytes.addAndGet(read.toLong())

                                    val nowMs = System.currentTimeMillis()
                                    val prevUi = lastUiMs.get()
                                    if (nowMs - prevUi > 220 && lastUiMs.compareAndSet(prevUi, nowMs)) {
                                        val dtSec = ((System.nanoTime() - startNs) / 1e9).coerceAtLeast(0.05)
                                        val bps = (sessNow / dtSec).toLong().coerceAtLeast(0L)
                                        val filePct = ((totalNow * 100L) / item.size).toInt().coerceIn(0, 100)
                                        TransferStateBus.update(
                                            TransferState(
                                                active = true,
                                                totalFiles = totalFiles,
                                                currentIndex = fileNum,
                                                completedFiles = stats.completed,
                                                skippedFiles = stats.skipped,
                                                failedFiles = stats.failed,
                                                trashedFiles = stats.trashed,
                                                permanentlyDeletedFiles = stats.permDeleted,
                                                keptFilteredFiles = stats.keptFiltered,
                                                trashFullKeptFiles = stats.trashFullKept,
                                                currentFileName = displayName,
                                                fileBytesSent = totalNow.coerceAtMost(item.size),
                                                fileTotalBytes = item.size,
                                                speedBps = bps,
                                                resumed = resumed,
                                                parallel = true,
                                                statusText = "⚡ Parallel ${streamCount}x • ไฟล์ $fileNum/$totalFiles • $filePct% • ${formatSpeed(bps)}"
                                            )
                                        )
                                        val prevNotif = lastNotifMs.get()
                                        if (nowMs - prevNotif > 500 && lastNotifMs.compareAndSet(prevNotif, nowMs)) {
                                            val overallPct = (((fileNum - 1) * 100L + filePct) / totalFiles).toInt().coerceIn(0, 100)
                                            updateNotification("⚡ ($fileNum/$totalFiles) ${item.name} • $filePct% • ${formatSpeed(bps)}", overallPct, 100, false)
                                        }
                                    }
                                }
                                out.flush()
                            }

                            val code = conn.responseCode
                            if (code !in 200..299) {
                                drainQuietly(conn.errorStream)
                                throw IOException("HTTP $code")
                            }
                            // Drain inputStream cleanly WITHOUT disconnect() so HTTP Keep-Alive reuses the TCP socket!
                            drainQuietly(conn.inputStream)
                            ok = true
                            break
                        } catch (e: Exception) {
                            lastErr = e
                            Log.w(TAG, "Parallel range ${range.start} retry #$attempt: ${e.message}")
                            if (attempt < MAX_RETRIES) {
                                try {
                                    Thread.sleep(minOf(5000L, attempt * 1000L))
                                } catch (_: InterruptedException) {
                                    return@submit
                                }
                            }
                        }
                    }
                    if (!ok) {
                        fatalErr.compareAndSet(null, lastErr ?: IOException("Parallel chunk failed at ${range.start}"))
                        return@submit
                    }
                }
            }
        }

        for (f in futures) {
            try { f.get() } catch (_: Exception) {}
        }
        pool.shutdownNow()
        fatalErr.get()?.let { throw it }
    }

    private fun computeChannelSha256(channel: java.nio.channels.FileChannel, fileSize: Long): String {
        val md = MessageDigest.getInstance("SHA-256")
        val buf = ByteArray(IO_BUF_SIZE)
        val bb = ByteBuffer.wrap(buf)
        var pos = 0L
        while (pos < fileSize) {
            val want = minOf(buf.size.toLong(), fileSize - pos).toInt()
            bb.clear()
            bb.limit(want)
            val n = channel.read(bb, pos)
            if (n <= 0) break
            md.update(buf, 0, n)
            pos += n
        }
        return bytesToHex(md.digest())
    }

    private fun uploadFileSequential(
        baseUrl: String,
        authToken: String,
        uploadId: String,
        item: TransferItem,
        displayName: String,
        fis: FileInputStream,
        initialOffset: Long,
        chunkSize: Int,
        resumed: Boolean,
        fileNum: Int,
        totalFiles: Int,
        stats: BatchStats,
        batchBytes: AtomicLong,
        emitPerChunkUi: Boolean
    ): String {
        val channel = fis.channel
        val buf = ByteArray(IO_BUF_SIZE)
        val md = MessageDigest.getInstance("SHA-256")
        var offset = initialOffset
        var hashedUpTo = 0L
        var hashDirty = offset > 0L
        var retries = 0
        var lastNotifTime = 0L

        while (offset < item.size) {
            if (cancelled.get()) return ""
            val toSend = minOf(chunkSize.toLong(), item.size - offset).toInt()
            val t0 = System.nanoTime()

            try {
                channel.position(offset)
                val chunkStartOffset = offset
                val conn = (URL("$baseUrl/api/uploads/$uploadId/chunk?offset=$offset").openConnection() as HttpURLConnection).apply {
                    requestMethod = "PUT"
                    doOutput = true
                    connectTimeout = 8000
                    readTimeout = 30000
                    setRequestProperty("Content-Type", "application/octet-stream")
                    setRequestProperty("Connection", "keep-alive")
                    if (authToken.isNotBlank()) setRequestProperty("X-LanBeam-Token", authToken)
                    setFixedLengthStreamingMode(toSend)
                }

                conn.outputStream.use { out ->
                    var remaining = toSend
                    var curPos = chunkStartOffset
                    while (remaining > 0) {
                        if (cancelled.get()) {
                            conn.disconnect()
                            return ""
                        }
                        val want = minOf(buf.size, remaining)
                        val n = fis.read(buf, 0, want)
                        if (n <= 0) throw IOException("Unexpected EOF at offset $curPos")
                        out.write(buf, 0, n)
                        if (!hashDirty && curPos == hashedUpTo) {
                            md.update(buf, 0, n)
                            hashedUpTo += n
                        } else {
                            hashDirty = true
                        }
                        curPos += n
                        remaining -= n
                    }
                    out.flush()
                }

                val code = conn.responseCode
                if (code == 409) {
                    val errBody = conn.errorStream?.bufferedReader()?.readText() ?: "{}"
                    val expected = JSONObject(errBody).optLong("expectedOffset", -1L)
                    if (expected >= 0) {
                        offset = expected
                        hashDirty = true
                        retries = 0
                        continue
                    }
                }
                if (code !in 200..299) {
                    drainQuietly(conn.errorStream)
                    throw IOException("HTTP $code")
                }
                val respText = conn.inputStream.bufferedReader().use { it.readText() }
                val newOffset = JSONObject(respText).optLong("receivedBytes", offset + toSend)
                val delta = (newOffset - offset).coerceAtLeast(0L)
                batchBytes.addAndGet(delta)
                val elapsedSec = ((System.nanoTime() - t0) / 1e9).coerceAtLeast(0.01)
                val speedBps = (delta / elapsedSec).toLong().coerceAtLeast(0L)
                offset = newOffset
                retries = 0

                if (emitPerChunkUi) {
                    val filePct = if (item.size > 0) ((offset * 100L) / item.size).toInt().coerceIn(0, 100) else 100
                    TransferStateBus.update(
                        TransferState(
                            active = true,
                            totalFiles = totalFiles,
                            currentIndex = fileNum,
                            completedFiles = stats.completed,
                            skippedFiles = stats.skipped,
                            failedFiles = stats.failed,
                            trashedFiles = stats.trashed,
                            permanentlyDeletedFiles = stats.permDeleted,
                            keptFilteredFiles = stats.keptFiltered,
                            trashFullKeptFiles = stats.trashFullKept,
                            currentFileName = displayName,
                            fileBytesSent = offset,
                            fileTotalBytes = item.size,
                            speedBps = speedBps,
                            resumed = resumed,
                            statusText = "ไฟล์ $fileNum/$totalFiles • $filePct% • ${formatSpeed(speedBps)}"
                        )
                    )
                    val now = System.currentTimeMillis()
                    if (now - lastNotifTime > 400 || offset >= item.size) {
                        lastNotifTime = now
                        val overallPct = (((fileNum - 1) * 100L + filePct) / totalFiles).toInt().coerceIn(0, 100)
                        updateNotification("($fileNum/$totalFiles) ${item.name} • $filePct% • ${formatSpeed(speedBps)}", overallPct, 100, false)
                    }
                }
            } catch (e: Exception) {
                if (cancelled.get()) return ""
                hashDirty = true
                retries++
                Log.w(TAG, "Chunk retry #$retries at offset $offset: ${e.message}")
                if (retries > MAX_RETRIES) {
                    throw IOException("เครือข่ายขัดข้องซ้ำเกิน $MAX_RETRIES ครั้ง (${e.message})")
                }
                try { Thread.sleep(minOf(5000L, retries * 1000L)) } catch (_: InterruptedException) { return "" }
                queryServerOffset(baseUrl, uploadId, authToken)?.let { offset = it }
            }
        }

        return if (hashDirty || hashedUpTo != item.size) {
            computeChannelSha256(channel, item.size)
        } else {
            bytesToHex(md.digest())
        }
    }

    private fun drainQuietly(stream: java.io.InputStream?) {
        if (stream == null) return
        try {
            stream.use {
                val b = ByteArray(1024)
                while (it.read(b) > 0) {}
            }
        } catch (_: Exception) {}
    }

    private fun bytesToHex(bytes: ByteArray): String {
        val hexChars = "0123456789abcdef"
        val sb = StringBuilder(bytes.size * 2)
        for (b in bytes) {
            val v = b.toInt() and 0xFF
            sb.append(hexChars[v ushr 4])
            sb.append(hexChars[v and 0x0F])
        }
        return sb.toString()
    }

    private fun postJsonWithRetry(urlStr: String, jsonBody: String, authToken: String): JSONObject {
        var lastErr: Exception? = null
        val maxAttempts = 8
        for (attempt in 1..maxAttempts) {
            if (cancelled.get()) throw IOException("Cancelled")
            try {
                return postJson(urlStr, jsonBody, authToken)
            } catch (e: InsufficientStorageException) {
                throw e
            } catch (e: Exception) {
                lastErr = e
                if (attempt < maxAttempts && !cancelled.get()) {
                    TransferStateBus.update(
                        TransferStateBus.current.copy(
                            retries = attempt,
                            statusText = "เครือข่ายตอบช้า กำลังลองใหม่ ($attempt/$maxAttempts)..."
                        )
                    )
                    try { Thread.sleep(minOf(4000L, attempt * 1000L)) } catch (_: InterruptedException) { throw e }
                }
            }
        }
        throw lastErr ?: IOException("Request failed")
    }

    private fun postJson(urlStr: String, jsonBody: String, authToken: String): JSONObject {
        val conn = (URL(urlStr).openConnection() as HttpURLConnection).apply {
            requestMethod = "POST"
            doOutput = true
            connectTimeout = 4000
            readTimeout = 60000
            setRequestProperty("Content-Type", "application/json; charset=utf-8")
            setRequestProperty("Connection", "keep-alive")
            if (authToken.isNotBlank()) setRequestProperty("X-LanBeam-Token", authToken)
        }
        activeConn.set(conn)
        try {
            val bytes = jsonBody.toByteArray(Charsets.UTF_8)
            conn.setFixedLengthStreamingMode(bytes.size)
            conn.outputStream.use { it.write(bytes) }
            val code = conn.responseCode
            if (code == 507) {
                val errBody = conn.errorStream?.bufferedReader()?.use { it.readText() } ?: "{}"
                val freeB = JSONObject(errBody).optLong("freeBytes", 0L)
                throw InsufficientStorageException(freeB)
            }
            if (code !in 200..299) {
                val errBody = conn.errorStream?.bufferedReader()?.use { it.readText() } ?: ""
                throw IOException("HTTP $code $errBody")
            }
            val text = conn.inputStream.bufferedReader(Charsets.UTF_8).use { it.readText() }
            return if (text.isBlank()) JSONObject() else JSONObject(text)
        } finally {
            activeConn.compareAndSet(conn, null)
        }
    }

    private fun queryServerOffset(baseUrl: String, uploadId: String, authToken: String): Long? {
        return try {
            val conn = (URL("$baseUrl/api/uploads/$uploadId/status").openConnection() as HttpURLConnection).apply {
                requestMethod = "GET"
                connectTimeout = 3000
                readTimeout = 3000
                if (authToken.isNotBlank()) setRequestProperty("X-LanBeam-Token", authToken)
            }
            if (conn.responseCode != 200) {
                drainQuietly(conn.errorStream)
                return null
            }
            val obj = JSONObject(conn.inputStream.bufferedReader().use { it.readText() })
            if (obj.has("receivedBytes")) obj.getLong("receivedBytes") else null
        } catch (_: Exception) {
            null
        }
    }

    private fun ensureNotificationChannel() {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val ch = NotificationChannel(CHANNEL_ID, "การส่งไฟล์ LanBeam (พื้นหลัง)", NotificationManager.IMPORTANCE_DEFAULT).apply {
            setSound(null, null)
            enableVibration(false)
            setShowBadge(false)
        }
        nm.createNotificationChannel(ch)
    }

    private fun buildNotification(text: String, progress: Int, max: Int, indeterminate: Boolean): Notification {
        val openIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java).apply {
                flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val cancelIntent = PendingIntent.getService(
            this, 1, Intent(this, TransferService::class.java).apply { action = ACTION_CANCEL },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val isActiveTransfer = max > 0
        val b = Notification.Builder(this, CHANNEL_ID)
            .setContentTitle("LanBeam v${LanDiscovery.APP_VERSION}")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.stat_sys_upload)
            .setContentIntent(openIntent)
            .setOnlyAlertOnce(true)
            .setOngoing(isActiveTransfer)
            .setCategory(Notification.CATEGORY_PROGRESS)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            b.setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE)
        }
        if (isActiveTransfer) {
            b.setProgress(max, progress, indeterminate)
            b.addAction(Notification.Action.Builder(null, "ยกเลิก", cancelIntent).build())
        }
        return b.build()
    }

    private fun updateNotification(text: String, progress: Int, max: Int, indeterminate: Boolean) {
        try {
            val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            nm.notify(NOTIF_ID, buildNotification(text, progress, max, indeterminate))
        } catch (_: Exception) {}
    }

    private fun formatSpeed(bps: Long): String {
        val mb = bps.toDouble() / (1024.0 * 1024.0)
        return String.format("%.1f MB/s", mb)
    }

    private fun formatBytes(b: Long): String {
        val gb = b.toDouble() / (1024.0 * 1024.0 * 1024.0)
        return if (gb >= 1.0) String.format("%.1f GB", gb)
        else String.format("%.1f MB", b.toDouble() / (1024.0 * 1024.0))
    }
}
