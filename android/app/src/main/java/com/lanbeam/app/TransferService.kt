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
import org.json.JSONObject
import java.io.File
import java.io.FileInputStream
import java.io.FileOutputStream
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import java.util.ArrayDeque
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.atomic.AtomicBoolean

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
        private const val CHANNEL_ID = "lanbeam_transfer"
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

        const val EXTRA_OUTBOX_ID = "outbox_id"
        const val EXTRA_OUTBOX_NAME = "outbox_name"
        const val EXTRA_OUTBOX_SIZE = "outbox_size"

        private const val DEFAULT_CHUNK_SIZE = 4 * 1024 * 1024 // 4 MiB
        private const val IO_BUF_SIZE = 256 * 1024 // 256 KiB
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

    private val cancelled = AtomicBoolean(false)
    private var workerThread: Thread? = null
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        ensureNotificationChannel()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_CANCEL) {
            cancelled.set(true)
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

        if (intent?.action == ACTION_DOWNLOAD_OUTBOX) {
            val host = intent.getStringExtra(EXTRA_HOST) ?: return START_NOT_STICKY
            val port = intent.getIntExtra(EXTRA_PORT, 8765)
            val itemId = intent.getStringExtra(EXTRA_OUTBOX_ID) ?: return START_NOT_STICKY
            val itemName = intent.getStringExtra(EXTRA_OUTBOX_NAME) ?: "file.bin"
            val itemSize = intent.getLongExtra(EXTRA_OUTBOX_SIZE, 0L)
            startDownloadWorker(host, port, itemId, itemName, itemSize)
            return START_NOT_STICKY
        }

        val host = intent?.getStringExtra(EXTRA_HOST) ?: return START_NOT_STICKY
        val port = intent.getIntExtra(EXTRA_PORT, 8765)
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
        val startMsg = if (treeUri != null) "กำลังสแกนโฟลเดอร์เพื่อส่งไป $host..." else "เตรียมส่ง ${uris?.size ?: 0} ไฟล์ไปยัง $host..."
        startForegroundWithNotif(startMsg, 0, 100, true)
        acquireLocks()

        workerThread?.interrupt()
        workerThread = Thread {
            try {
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
                    host, port, items,
                    skipExisting = skipExisting,
                    deleteAfterSend = deleteAfterSend,
                    allowPermanentFallback = allowPermanentFallback,
                    filter = deleteFilter
                )
            } finally {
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

    private fun startDownloadWorker(host: String, port: Int, itemId: String, itemName: String, expectedSize: Long) {
        cancelled.set(false)
        startForegroundWithNotif("กำลังรับ $itemName จาก PC...", 0, 100, false)
        acquireLocks()

        workerThread?.interrupt()
        workerThread = Thread {
            try {
                runOutboxDownload(host, port, itemId, itemName, expectedSize)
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

    private fun runOutboxDownload(host: String, port: Int, itemId: String, itemName: String, expectedSize: Long) {
        val baseUrl = "http://$host:$port"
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
            }
            try {
                val code = conn.responseCode
                if (code !in 200..299) {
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
                                if (now - lastNotif > 450) {
                                    lastNotif = now
                                    updateNotification("รับ $itemName • $pct% • ${formatSpeed(bps)}", pct, 100, false)
                                }
                            }
                        }
                    }
                    fos.flush()
                    try { fos.fd.sync() } catch (_: Exception) {}
                }
            } finally {
                conn.disconnect()
            }

            if (totalSize > 0 && downloaded != totalSize) {
                partFile.delete()
                throw IOException("ขนาดไฟล์ไม่ครบ (ได้ $downloaded / $totalSize bytes)")
            }

            if (!partFile.renameTo(finalFile)) {
                partFile.copyTo(finalFile, overwrite = true)
                partFile.delete()
            }
            MediaScannerConnection.scanFile(this, arrayOf(finalFile.absolutePath), null, null)

            // Confirm download + SHA-256 with PC so PC can safely move source to Windows Recycle Bin
            val shaHex = bytesToHex(md.digest())
            TransferStateBus.update(
                TransferState(
                    active = true,
                    totalFiles = 1,
                    currentIndex = 1,
                    currentFileName = "รับจาก PC: $itemName",
                    fileBytesSent = downloaded,
                    fileTotalBytes = downloaded,
                    statusText = "กำลังตรวจสอบ SHA-256 กับ PC..."
                )
            )
            val confirmBody = JSONObject().apply {
                put("receivedBytes", downloaded)
                put("sha256", shaHex)
            }.toString()
            val confirmResp = postJsonWithRetry("$baseUrl/api/outbox/$itemId/confirm-downloaded", confirmBody)
            val pcAction = confirmResp.optString("action", "kept")
            val pcNote = confirmResp.optString("note", "")
            val summary = when (pcAction) {
                "trashed" -> "✓ รับสำเร็จ (SHA-256 ตรง) • ย้ายต้นทางบน PC ลงถังขยะ Windows แล้ว\nบันทึกที่: Download/LanBeam/${finalFile.name}"
                "deleted_permanently" -> "✓ รับสำเร็จ (SHA-256 ตรง) • ลบต้นทางบน PC ถาวรแล้ว\nบันทึกที่: Download/LanBeam/${finalFile.name}"
                "trash_full_pending" -> "✓ รับสำเร็จ (SHA-256 ตรง) • ถังขยะบน PC เต็ม (รอยืนยันบนหน้าจอ PC)\nบันทึกที่: Download/LanBeam/${finalFile.name}"
                "kept_filtered" -> "✓ รับสำเร็จ (SHA-256 ตรง) • เก็บต้นทางบน PC ไว้ ($pcNote)\nบันทึกที่: Download/LanBeam/${finalFile.name}"
                else -> "✓ รับสำเร็จ (SHA-256 ตรง)\nบันทึกที่: Download/LanBeam/${finalFile.name}"
            }
            TransferStateBus.update(
                TransferState(
                    active = false,
                    totalFiles = 1,
                    currentIndex = 1,
                    completedFiles = 1,
                    currentFileName = itemName,
                    fileBytesSent = downloaded,
                    fileTotalBytes = downloaded,
                    statusText = summary,
                    doneAll = true
                )
            )
            updateNotification("รับ $itemName สำเร็จ ✓", 100, 100, false)
        } catch (e: Exception) {
            partFile.delete()
            val msg = e.message ?: e.javaClass.simpleName
            TransferStateBus.update(
                TransferState(
                    active = false,
                    totalFiles = 1,
                    currentIndex = 1,
                    currentFileName = itemName,
                    statusText = "รับไฟล์จาก PC ไม่สำเร็จ",
                    errorText = msg
                )
            )
            updateNotification("รับ $itemName ล้มเหลว: $msg", 0, 0, false)
        }
    }

    private fun acquireLocks() {
        try {
            val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
            wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "LanBeam:TransferLock").apply {
                acquire(4 * 60 * 60 * 1000L)
            }
        } catch (_: Exception) {}
        try {
            val wm = applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
            @Suppress("DEPRECATION")
            wifiLock = wm.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "LanBeam:WifiLock").apply {
                acquire()
            }
        } catch (_: Exception) {}
    }

    private fun releaseLocks() {
        try { wakeLock?.let { if (it.isHeld) it.release() } } catch (_: Exception) {}
        try { wifiLock?.let { if (it.isHeld) it.release() } } catch (_: Exception) {}
        wakeLock = null
        wifiLock = null
    }

    private fun resolveSingleUri(uri: Uri): TransferItem {
        var name: String? = null
        var size = -1L
        var lastMod = 0L

        // 1. Query ONLY standard OpenableColumns first (some Gallery/FileProvider implementations
        //    throw IllegalArgumentException if DocumentsContract.COLUMN_LAST_MODIFIED is included!)
        try {
            contentResolver.query(
                uri,
                arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE),
                null, null, null
            )?.use { c ->
                if (c.moveToFirst()) {
                    val nameIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    if (nameIdx >= 0 && !c.isNull(nameIdx)) {
                        val n = c.getString(nameIdx)?.trim()
                        if (!n.isNullOrBlank()) name = n
                    }
                    val sizeIdx = c.getColumnIndex(OpenableColumns.SIZE)
                    if (sizeIdx >= 0 && !c.isNull(sizeIdx)) size = c.getLong(sizeIdx)
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "OpenableColumns query failed for $uri: ${e.message}")
        }

        // 2. Fallback: query with null projection if standard projection failed or missed DISPLAY_NAME
        if (name.isNullOrBlank() || size < 0) {
            try {
                contentResolver.query(uri, null, null, null, null)?.use { c ->
                    if (c.moveToFirst()) {
                        if (name.isNullOrBlank()) {
                            val nIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                            if (nIdx >= 0 && !c.isNull(nIdx)) {
                                val n = c.getString(nIdx)?.trim()
                                if (!n.isNullOrBlank()) name = n
                            }
                        }
                        if (size < 0) {
                            val sIdx = c.getColumnIndex(OpenableColumns.SIZE)
                            if (sIdx >= 0 && !c.isNull(sIdx)) size = c.getLong(sIdx)
                        }
                        val docModIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_LAST_MODIFIED)
                        if (docModIdx >= 0 && !c.isNull(docModIdx)) {
                            lastMod = c.getLong(docModIdx)
                        } else {
                            val mediaModIdx = c.getColumnIndex(MediaStore.MediaColumns.DATE_MODIFIED)
                            if (mediaModIdx >= 0 && !c.isNull(mediaModIdx)) {
                                val sec = c.getLong(mediaModIdx)
                                if (sec > 0) lastMod = if (sec < 10_000_000_000L) sec * 1000L else sec
                            }
                        }
                    }
                }
            } catch (_: Exception) {}
        }

        // 3. Separately query last_modified / date_modified so unsupported columns never break filename lookup
        if (lastMod <= 0L) {
            try {
                contentResolver.query(uri, arrayOf(DocumentsContract.Document.COLUMN_LAST_MODIFIED), null, null, null)?.use { c ->
                    if (c.moveToFirst() && !c.isNull(0)) lastMod = c.getLong(0)
                }
            } catch (_: Exception) {}
        }
        if (lastMod <= 0L) {
            try {
                contentResolver.query(uri, arrayOf(MediaStore.MediaColumns.DATE_MODIFIED), null, null, null)?.use { c ->
                    if (c.moveToFirst() && !c.isNull(0)) {
                        val sec = c.getLong(0)
                        if (sec > 0) lastMod = if (sec < 10_000_000_000L) sec * 1000L else sec
                    }
                }
            } catch (_: Exception) {}
        }

        // 4. Real file fallback (gives exact filename + extension + mtime when All Files Access is granted)
        val realFile = try { TrashManager.resolveRealFile(this, uri) } catch (_: Exception) { null }
        if (realFile != null && realFile.exists()) {
            if (name.isNullOrBlank() || !name!!.contains('.')) {
                name = realFile.name
            }
            if (size < 0) size = realFile.length()
            if (lastMod <= 0L) lastMod = realFile.lastModified()
        }

        // 5. Fallback to URI lastPathSegment if it looks like a filename
        if (name.isNullOrBlank()) {
            val seg = uri.lastPathSegment?.substringAfterLast('/')?.substringAfterLast(':')?.trim()
            if (!seg.isNullOrBlank() && seg.contains('.')) {
                name = seg
            }
        }

        if (size < 0) {
            try {
                contentResolver.openAssetFileDescriptor(uri, "r")?.use { afd ->
                    if (afd.length >= 0) size = afd.length
                }
            } catch (_: Exception) {}
        }

        var finalName = name?.takeIf { it.isNotBlank() } ?: "file_${System.currentTimeMillis()}"

        // 6. Ensure file extension exists via MIME type or magic bytes sniffing
        if (!finalName.contains('.') || finalName.endsWith('.')) {
            val ext = guessExtensionFromMimeOrMagic(uri)
            if (!ext.isNullOrBlank()) {
                finalName = finalName.trimEnd('.') + "." + ext
            }
        }

        return TransferItem(uri, finalName, size.coerceAtLeast(0L), lastMod, "")
    }

    private fun guessExtensionFromMimeOrMagic(uri: Uri): String? {
        // Try ContentResolver MIME type first
        val mime = try { contentResolver.getType(uri)?.lowercase() } catch (_: Exception) { null }
        if (!mime.isNullOrBlank() && mime != "application/octet-stream" && mime != "*/*") {
            when (mime) {
                "image/jpeg", "image/jpg" -> return "jpg"
                "image/png" -> return "png"
                "image/webp" -> return "webp"
                "image/heic" -> return "heic"
                "image/heif" -> return "heif"
                "image/gif" -> return "gif"
                "video/mp4" -> return "mp4"
                "video/quicktime" -> return "mov"
                "video/x-matroska" -> return "mkv"
                "application/pdf" -> return "pdf"
            }
            val mapped = MimeTypeMap.getSingleton().getExtensionFromMimeType(mime)
            if (!mapped.isNullOrBlank()) return mapped
        }

        // Fallback: sniff magic bytes (first 16 bytes)
        try {
            contentResolver.openInputStream(uri)?.use { ins ->
                val hdr = ByteArray(16)
                val n = ins.read(hdr)
                if (n >= 3 && hdr[0] == 0xFF.toByte() && hdr[1] == 0xD8.toByte() && hdr[2] == 0xFF.toByte()) {
                    return "jpg"
                }
                if (n >= 8 && hdr[0] == 0x89.toByte() && hdr[1] == 0x50.toByte() && hdr[2] == 0x4E.toByte() && hdr[3] == 0x47.toByte()) {
                    return "png"
                }
                if (n >= 6 && hdr[0] == 'G'.code.toByte() && hdr[1] == 'I'.code.toByte() && hdr[2] == 'F'.code.toByte()) {
                    return "gif"
                }
                if (n >= 12 &&
                    hdr[0] == 'R'.code.toByte() && hdr[1] == 'I'.code.toByte() && hdr[2] == 'F'.code.toByte() && hdr[3] == 'F'.code.toByte() &&
                    hdr[8] == 'W'.code.toByte() && hdr[9] == 'E'.code.toByte() && hdr[10] == 'B'.code.toByte() && hdr[11] == 'P'.code.toByte()
                ) {
                    return "webp"
                }
                if (n >= 12 && hdr[4] == 'f'.code.toByte() && hdr[5] == 't'.code.toByte() && hdr[6] == 'y'.code.toByte() && hdr[7] == 'p'.code.toByte()) {
                    val brand = String(hdr, 8, 4, Charsets.US_ASCII).lowercase()
                    return when {
                        brand.startsWith("hei") || brand == "mif1" -> "heic"
                        brand == "qt  " -> "mov"
                        else -> "mp4"
                    }
                }
                if (n >= 4 && hdr[0] == '%'.code.toByte() && hdr[1] == 'P'.code.toByte() && hdr[2] == 'D'.code.toByte() && hdr[3] == 'F'.code.toByte()) {
                    return "pdf"
                }
            }
        } catch (_: Exception) {}
        return null
    }

    private fun scanFolderTree(treeUri: Uri): List<TransferItem> {
        val rootDocId = DocumentsContract.getTreeDocumentId(treeUri)
        var rootName = rootDocId.substringAfterLast('/').substringAfterLast(':').ifBlank { "Folder" }
        try {
            val rootDocUri = DocumentsContract.buildDocumentUriUsingTree(treeUri, rootDocId)
            contentResolver.query(
                rootDocUri,
                arrayOf(DocumentsContract.Document.COLUMN_DISPLAY_NAME),
                null, null, null
            )?.use { c ->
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
        TransferStateBus.update(
            TransferState(
                active = true,
                scanning = true,
                statusText = "กำลังสแกนโฟลเดอร์ \"$rootName\"..."
            )
        )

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
        Log.i(TAG, "Scanned folder '$rootName': ${out.size} files")
        return out
    }

    private fun runBatchUpload(
        host: String,
        port: Int,
        items: List<TransferItem>,
        skipExisting: Boolean,
        deleteAfterSend: Boolean,
        allowPermanentFallback: Boolean,
        filter: DeleteFilter
    ) {
        val baseUrl = "http://$host:$port"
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

        for ((idx, item) in items.withIndex()) {
            if (cancelled.get()) return
            val fileNum = idx + 1
            val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name

            try {
                val res = uploadOneFile(
                    baseUrl, item, fileNum, items.size,
                    completed, skipped, failed, trashed, permDeleted, keptFiltered, trashFullKept,
                    skipExisting
                )
                completed++
                if (res.skipped) {
                    skipped++
                    val now = System.currentTimeMillis()
                    if (now - lastNotifTime > 250 || fileNum == items.size) {
                        lastNotifTime = now
                        val overallPct = ((fileNum * 100L) / items.size).toInt().coerceIn(0, 100)
                        TransferStateBus.update(
                            TransferState(
                                active = true,
                                totalFiles = items.size,
                                currentIndex = fileNum,
                                completedFiles = completed,
                                skippedFiles = skipped,
                                failedFiles = failed,
                                trashedFiles = trashed,
                                permanentlyDeletedFiles = permDeleted,
                                keptFilteredFiles = keptFiltered,
                                trashFullKeptFiles = trashFullKept,
                                currentFileName = displayName,
                                fileBytesSent = item.size,
                                fileTotalBytes = item.size,
                                statusText = "กำลังส่ง ($fileNum/${items.size}) • ข้ามไฟล์ที่มีแล้ว $skipped ไฟล์"
                            )
                        )
                        updateNotification("($fileNum/${items.size}) ข้ามไฟล์ซ้ำ $skipped • ${item.name}", overallPct, 100, false)
                    }
                } else if (deleteAfterSend && res.verified) {
                    // File transfer & SHA-256 verified 100% by PC -> evaluate DeleteFilter before touching source!
                    val decision = filter.evaluate(item.name, item.subDir, item.size, item.uri.toString())
                    if (!decision.allowDelete) {
                        keptFiltered++
                        Log.i(TAG, "Kept by filter ($displayName): ${decision.reason}")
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
                            TrashOutcome.TRASHED -> trashed++
                            TrashOutcome.DELETED_PERMANENTLY -> permDeleted++
                            TrashOutcome.NEEDS_MEDIASTORE_TRASH -> {
                                trashRes.mediaStoreUri?.let { pendingMediaTrash.add(it) }
                            }
                            TrashOutcome.TRASH_FULL_KEPT, TrashOutcome.FAILED -> {
                                trashFullKept++
                                pendingPermList.add(
                                    PendingPermanentItem(item.uri, displayName, item.size, res.sha256, trashRes.message)
                                )
                            }
                        }
                    }
                }
            } catch (e: InsufficientStorageException) {
                val msg = "พื้นที่ไดรฟ์ปลายทางบน PC ไม่พอ! (เหลือ ${formatBytes(e.freeBytes)})"
                Log.w(TAG, msg)
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = items.size,
                        currentIndex = fileNum,
                        completedFiles = completed,
                        skippedFiles = skipped,
                        failedFiles = failed,
                        trashedFiles = trashed,
                        permanentlyDeletedFiles = permDeleted,
                        keptFilteredFiles = keptFiltered,
                        trashFullKeptFiles = trashFullKept,
                        currentFileName = displayName,
                        fileTotalBytes = item.size,
                        statusText = "หยุดชั่วคราว (เสร็จแล้ว $completed/${items.size} ไฟล์)",
                        errorText = msg,
                        pendingMediaStoreTrashUris = pendingMediaTrash.toList(),
                        pendingPermanentItems = pendingPermList.toList()
                    )
                )
                updateNotification("พื้นที่บน PC ไม่พอ (${formatBytes(e.freeBytes)})", 0, 0, false)
                return
            } catch (e: FileReadException) {
                failed++
                Log.w(TAG, "Skipping unreadable file $displayName: ${e.message}")
            } catch (e: Exception) {
                if (cancelled.get()) return
                val msg = e.message ?: e.javaClass.simpleName
                Log.w(TAG, "Upload failed for $displayName: $msg")
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = items.size,
                        currentIndex = fileNum,
                        completedFiles = completed,
                        skippedFiles = skipped,
                        failedFiles = failed,
                        trashedFiles = trashed,
                        permanentlyDeletedFiles = permDeleted,
                        keptFilteredFiles = keptFiltered,
                        trashFullKeptFiles = trashFullKept,
                        currentFileName = displayName,
                        fileTotalBytes = item.size,
                        statusText = "หยุดกลางทาง ($completed/${items.size} ไฟล์) — กดส่งใหม่เพื่อต่อจากจุดเดิมได้ทันที",
                        errorText = msg,
                        pendingMediaStoreTrashUris = pendingMediaTrash.toList(),
                        pendingPermanentItems = pendingPermList.toList()
                    )
                )
                updateNotification("หยุดที่ไฟล์ $fileNum/${items.size} — แตะเพื่อส่งต่อ", 0, 0, false)
                return
            }
        }

        val summary = buildString {
            append("ส่งเสร็จสมบูรณ์ ${completed - skipped}/${items.size} ไฟล์ (SHA-256 ✓)")
            if (skipped > 0) append(" • ข้ามซ้ำ $skipped")
            if (trashed > 0) append("\n🗑️ ย้ายลงถังขยะ LanBeam แล้ว $trashed ไฟล์")
            if (permDeleted > 0) append("\n🔥 ลบถาวรแล้ว $permDeleted ไฟล์")
            if (keptFiltered > 0) append("\n🛡️ เก็บไว้ตามฟิลเตอร์ $keptFiltered ไฟล์")
            if (trashFullKept > 0) append("\n⚠️ ถังขยะเต็ม/ลงถังขยะไม่ได้ (เก็บไว้รอยืนยัน) $trashFullKept ไฟล์")
            if (pendingMediaTrash.isNotEmpty()) append("\n🗑️ รอกดย้ายลงถังขยะระบบ ${pendingMediaTrash.size} ไฟล์")
            if (failed > 0) append("\n• อ่านไม่ได้ $failed ไฟล์")
        }
        TransferStateBus.update(
            TransferState(
                active = false,
                totalFiles = items.size,
                currentIndex = items.size,
                completedFiles = completed,
                skippedFiles = skipped,
                failedFiles = failed,
                trashedFiles = trashed,
                permanentlyDeletedFiles = permDeleted,
                keptFilteredFiles = keptFiltered,
                trashFullKeptFiles = trashFullKept,
                statusText = summary,
                doneAll = true,
                pendingMediaStoreTrashUris = pendingMediaTrash.toList(),
                pendingPermanentItems = pendingPermList.toList()
            )
        )
        updateNotification("ส่งเสร็จ ${completed - skipped}/${items.size} ไฟล์ ✓", 100, 100, false)
    }

    private class InsufficientStorageException(val freeBytes: Long) : IOException("Insufficient storage")
    private class FileReadException(msg: String) : IOException(msg)

    private fun uploadOneFile(
        baseUrl: String,
        item: TransferItem,
        fileNum: Int,
        totalFiles: Int,
        completedSoFar: Int,
        skippedSoFar: Int,
        failedSoFar: Int,
        trashedSoFar: Int,
        permDeletedSoFar: Int,
        keptFilteredSoFar: Int,
        trashFullKeptSoFar: Int,
        skipExisting: Boolean
    ): UploadResult {
        val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name
        val fingerprint = "${item.subDir}|${item.name}|${item.size}|${item.lastModified}"
        val initJson = JSONObject().apply {
            put("fileName", item.name)
            put("fileSize", item.size)
            put("lastModified", item.lastModified)
            put("fingerprint", fingerprint)
            put("subDir", item.subDir)
            put("skipExisting", skipExisting)
            put("source", "${Build.MANUFACTURER} ${Build.MODEL}")
        }

        // 1. Init (or auto-skip / auto-resume)
        val initResp = postJsonWithRetry("$baseUrl/api/uploads/init", initJson.toString())
        if (initResp.optBoolean("skipped", false)) {
            return UploadResult(skipped = true, verified = false, sha256 = "")
        }
        val uploadId = initResp.getString("uploadId")
        var offset = initResp.optLong("offset", 0L)
        val chunkSize = initResp.optInt("chunkSize", DEFAULT_CHUNK_SIZE).coerceAtLeast(1024 * 1024)
        val resumed = initResp.optBoolean("resumed", false)

        val pfd = try {
            contentResolver.openFileDescriptor(item.uri, "r")
        } catch (e: Exception) {
            throw FileReadException("เปิดอ่านไฟล์ไม่ได้: ${item.name} (${e.message})")
        } ?: throw FileReadException("เปิดอ่านไฟล์ไม่ได้: ${item.name}")

        val buf = ByteArray(IO_BUF_SIZE)
        val md = MessageDigest.getInstance("SHA-256")
        var hashedUpTo = 0L
        var hashDirty = offset > 0L // if resumed, compute full SHA-256 cleanly at end

        val finalSha256: String = pfd.use { descriptor ->
            FileInputStream(descriptor.fileDescriptor).use { fis ->
                val channel = fis.channel
                var retries = 0
                var lastNotifTime = 0L

                while (offset < item.size) {
                    if (cancelled.get()) return UploadResult(skipped = false, verified = false, sha256 = "")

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
                            setFixedLengthStreamingMode(toSend)
                        }

                        try {
                            conn.outputStream.use { out ->
                                var remaining = toSend
                                var curPos = chunkStartOffset
                                while (remaining > 0) {
                                    if (cancelled.get()) {
                                        conn.disconnect()
                                        return UploadResult(skipped = false, verified = false, sha256 = "")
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
                                throw IOException("HTTP $code")
                            }
                            val respText = conn.inputStream.bufferedReader().readText()
                            val newOffset = JSONObject(respText).optLong("receivedBytes", offset + toSend)
                            val elapsedSec = ((System.nanoTime() - t0) / 1e9).coerceAtLeast(0.01)
                            val speedBps = ((newOffset - offset) / elapsedSec).toLong().coerceAtLeast(0L)
                            offset = newOffset
                            retries = 0

                            val filePct = if (item.size > 0) ((offset * 100L) / item.size).toInt().coerceIn(0, 100) else 100
                            val skipNote = if (skippedSoFar > 0) " • ข้าม $skippedSoFar" else ""
                            val trashNote = if (trashedSoFar > 0) " • 🗑️$trashedSoFar" else ""
                            TransferStateBus.update(
                                TransferState(
                                    active = true,
                                    totalFiles = totalFiles,
                                    currentIndex = fileNum,
                                    completedFiles = completedSoFar,
                                    skippedFiles = skippedSoFar,
                                    failedFiles = failedSoFar,
                                    trashedFiles = trashedSoFar,
                                    permanentlyDeletedFiles = permDeletedSoFar,
                                    keptFilteredFiles = keptFilteredSoFar,
                                    trashFullKeptFiles = trashFullKeptSoFar,
                                    currentFileName = displayName,
                                    fileBytesSent = offset,
                                    fileTotalBytes = item.size,
                                    speedBps = speedBps,
                                    resumed = resumed,
                                    retries = 0,
                                    statusText = "ไฟล์ $fileNum/$totalFiles$skipNote$trashNote • $filePct% • ${formatSpeed(speedBps)}"
                                )
                            )

                            val now = System.currentTimeMillis()
                            if (now - lastNotifTime > 400 || offset >= item.size) {
                                lastNotifTime = now
                                val overallPct = (((fileNum - 1) * 100L + filePct) / totalFiles).toInt().coerceIn(0, 100)
                                updateNotification(
                                    "($fileNum/$totalFiles) ${item.name} • $filePct% • ${formatSpeed(speedBps)}",
                                    overallPct, 100, false
                                )
                            }
                        } finally {
                            conn.disconnect()
                        }
                    } catch (e: Exception) {
                        if (cancelled.get()) return UploadResult(skipped = false, verified = false, sha256 = "")
                        hashDirty = true
                        retries++
                        Log.w(TAG, "Chunk retry #$retries at offset $offset: ${e.message}")
                        if (retries > MAX_RETRIES) {
                            throw IOException("Wi-Fi ขัดข้องซ้ำเกิน $MAX_RETRIES ครั้ง (${e.message})")
                        }
                        TransferStateBus.update(
                            TransferStateBus.current.copy(
                                retries = retries,
                                statusText = "เน็ตสะดุด กำลังต่ออัตโนมัติ (ครั้งที่ $retries/$MAX_RETRIES)..."
                            )
                        )
                        try {
                            Thread.sleep(minOf(5000L, retries * 1000L))
                        } catch (_: InterruptedException) {
                            return UploadResult(skipped = false, verified = false, sha256 = "")
                        }
                        queryServerOffset(baseUrl, uploadId)?.let { srvOff ->
                            offset = srvOff
                        }
                    }
                }

                // Finalize SHA-256 (if resumed or retried, re-stream from 0 once so digest is guaranteed exact)
                if (hashDirty || hashedUpTo != item.size) {
                    val cleanMd = MessageDigest.getInstance("SHA-256")
                    channel.position(0L)
                    var left = item.size
                    while (left > 0) {
                        val want = minOf(buf.size.toLong(), left).toInt()
                        val n = fis.read(buf, 0, want)
                        if (n <= 0) break
                        cleanMd.update(buf, 0, n)
                        left -= n
                    }
                    bytesToHex(cleanMd.digest())
                } else {
                    bytesToHex(md.digest())
                }
            }
        }

        // 3. Complete + verify SHA-256 on PC (PC also calls fsync before rename!)
        val completeBody = JSONObject().put("sha256", finalSha256).toString()
        val completeResp = postJsonWithRetry("$baseUrl/api/uploads/$uploadId/complete", completeBody)
        val verified = completeResp.optBoolean("verified", false)
        return UploadResult(skipped = false, verified = verified, sha256 = finalSha256)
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

    private fun postJsonWithRetry(urlStr: String, jsonBody: String): JSONObject {
        var lastErr: Exception? = null
        for (attempt in 1..6) {
            if (cancelled.get()) throw IOException("Cancelled")
            try {
                return postJson(urlStr, jsonBody)
            } catch (e: InsufficientStorageException) {
                throw e
            } catch (e: Exception) {
                lastErr = e
                if (attempt < 6) {
                    try { Thread.sleep(attempt * 1000L) } catch (_: InterruptedException) { throw e }
                }
            }
        }
        throw lastErr ?: IOException("Request failed")
    }

    private fun postJson(urlStr: String, jsonBody: String): JSONObject {
        val conn = (URL(urlStr).openConnection() as HttpURLConnection).apply {
            requestMethod = "POST"
            doOutput = true
            connectTimeout = 8000
            readTimeout = 45000 // allow fsync + SHA-256 verification on large resumed files
            setRequestProperty("Content-Type", "application/json; charset=utf-8")
        }
        try {
            val bytes = jsonBody.toByteArray(Charsets.UTF_8)
            conn.setFixedLengthStreamingMode(bytes.size)
            conn.outputStream.use { it.write(bytes) }
            val code = conn.responseCode
            if (code == 507) {
                val errBody = conn.errorStream?.bufferedReader()?.readText() ?: "{}"
                val freeB = JSONObject(errBody).optLong("freeBytes", 0L)
                throw InsufficientStorageException(freeB)
            }
            if (code !in 200..299) {
                val errBody = conn.errorStream?.bufferedReader()?.readText() ?: ""
                throw IOException("HTTP $code $errBody")
            }
            val text = conn.inputStream.bufferedReader(Charsets.UTF_8).readText()
            return if (text.isBlank()) JSONObject() else JSONObject(text)
        } finally {
            conn.disconnect()
        }
    }

    private fun queryServerOffset(baseUrl: String, uploadId: String): Long? {
        var conn: HttpURLConnection? = null
        return try {
            conn = (URL("$baseUrl/api/uploads/$uploadId/status").openConnection() as HttpURLConnection).apply {
                requestMethod = "GET"
                connectTimeout = 3000
                readTimeout = 3000
            }
            if (conn.responseCode != 200) return null
            val obj = JSONObject(conn.inputStream.bufferedReader().readText())
            if (obj.has("receivedBytes")) obj.getLong("receivedBytes") else null
        } catch (_: Exception) {
            null
        } finally {
            conn?.disconnect()
        }
    }

    private fun ensureNotificationChannel() {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val ch = NotificationChannel(CHANNEL_ID, "การส่งไฟล์ LanBeam", NotificationManager.IMPORTANCE_LOW)
        nm.createNotificationChannel(ch)
    }

    private fun buildNotification(text: String, progress: Int, max: Int, indeterminate: Boolean): Notification {
        val openIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val cancelIntent = PendingIntent.getService(
            this, 1, Intent(this, TransferService::class.java).apply { action = ACTION_CANCEL },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val b = Notification.Builder(this, CHANNEL_ID)
            .setContentTitle("LanBeam")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.stat_sys_upload)
            .setContentIntent(openIntent)
            .setOnlyAlertOnce(true)
        if (max > 0) {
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
