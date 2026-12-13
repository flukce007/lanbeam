package com.lanbeam.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.Uri
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.provider.DocumentsContract
import android.provider.OpenableColumns
import android.util.Log
import org.json.JSONObject
import java.io.FileInputStream
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.util.ArrayDeque
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.atomic.AtomicBoolean

data class TransferState(
    val active: Boolean = false,
    val scanning: Boolean = false,
    val totalFiles: Int = 0,
    val currentIndex: Int = 0,
    val completedFiles: Int = 0,
    val skippedFiles: Int = 0,
    val failedFiles: Int = 0,
    val currentFileName: String = "",
    val fileBytesSent: Long = 0,
    val fileTotalBytes: Long = 0,
    val speedBps: Long = 0,
    val resumed: Boolean = false,
    val retries: Int = 0,
    val statusText: String = "พร้อมส่งไฟล์",
    val errorText: String = "",
    val doneAll: Boolean = false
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
        const val EXTRA_URIS = "uris"
        const val EXTRA_TREE_URI = "tree_uri"
        const val EXTRA_SKIP_EXISTING = "skip_existing"
        const val EXTRA_HOST = "host"
        const val EXTRA_PORT = "port"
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
                    statusText = "ยกเลิกการส่งแล้ว"
                )
            )
            stopSelf()
            return START_NOT_STICKY
        }

        val host = intent?.getStringExtra(EXTRA_HOST) ?: return START_NOT_STICKY
        val port = intent.getIntExtra(EXTRA_PORT, 8765)
        val skipExisting = intent.getBooleanExtra(EXTRA_SKIP_EXISTING, false)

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
        val notif = buildNotification(startMsg, 0, 100, true)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        } else {
            startForeground(NOTIF_ID, notif)
        }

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
                runBatchUpload(host, port, items, skipExisting)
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

    private fun acquireLocks() {
        try {
            val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
            wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "LanBeam:TransferLock").apply {
                acquire(4 * 60 * 60 * 1000L) // up to 4 hours for huge multi-thousand-file folders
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
        var name = "file_${System.currentTimeMillis()}"
        var size = -1L
        var lastMod = 0L
        try {
            contentResolver.query(
                uri,
                arrayOf(
                    OpenableColumns.DISPLAY_NAME,
                    OpenableColumns.SIZE,
                    DocumentsContract.Document.COLUMN_LAST_MODIFIED
                ),
                null, null, null
            )?.use { c ->
                if (c.moveToFirst()) {
                    val nameIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    if (nameIdx >= 0 && !c.isNull(nameIdx)) name = c.getString(nameIdx)
                    val sizeIdx = c.getColumnIndex(OpenableColumns.SIZE)
                    if (sizeIdx >= 0 && !c.isNull(sizeIdx)) size = c.getLong(sizeIdx)
                    val modIdx = c.getColumnIndex(DocumentsContract.Document.COLUMN_LAST_MODIFIED)
                    if (modIdx >= 0 && !c.isNull(modIdx)) lastMod = c.getLong(modIdx)
                }
            }
        } catch (_: Exception) {}

        if (size < 0) {
            try {
                contentResolver.openAssetFileDescriptor(uri, "r")?.use { afd ->
                    if (afd.length >= 0) size = afd.length
                }
            } catch (_: Exception) {}
        }
        return TransferItem(uri, name, size.coerceAtLeast(0L), lastMod, "")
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

    private fun runBatchUpload(host: String, port: Int, items: List<TransferItem>, skipExisting: Boolean) {
        val baseUrl = "http://$host:$port"
        var completed = 0
        var skipped = 0
        var failed = 0
        var lastNotifTime = 0L

        for ((idx, item) in items.withIndex()) {
            if (cancelled.get()) return
            val fileNum = idx + 1
            val displayName = if (item.subDir.isNotBlank()) "${item.subDir}/${item.name}" else item.name

            try {
                val wasSkipped = uploadOneFile(baseUrl, item, fileNum, items.size, completed, skipped, failed, skipExisting)
                completed++
                if (wasSkipped) {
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
                                currentFileName = displayName,
                                fileBytesSent = item.size,
                                fileTotalBytes = item.size,
                                statusText = "กำลังส่ง ($fileNum/${items.size}) • ข้ามไฟล์ที่มีแล้ว $skipped ไฟล์"
                            )
                        )
                        updateNotification("($fileNum/${items.size}) ข้ามไฟล์ซ้ำ $skipped • ${item.name}", overallPct, 100, false)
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
                        currentFileName = displayName,
                        fileTotalBytes = item.size,
                        statusText = "หยุดชั่วคราว (เสร็จแล้ว $completed/${items.size} ไฟล์)",
                        errorText = msg
                    )
                )
                updateNotification("พื้นที่บน PC ไม่พอ (${formatBytes(e.freeBytes)})", 0, 0, false)
                return
            } catch (e: FileReadException) {
                // Single unreadable file inside a 1,000+ file folder: log and continue remaining files!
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
                        currentFileName = displayName,
                        fileTotalBytes = item.size,
                        statusText = "หยุดกลางทาง ($completed/${items.size} ไฟล์) — กดส่งใหม่เพื่อต่อจากจุดเดิมได้ทันที",
                        errorText = msg
                    )
                )
                updateNotification("หยุดที่ไฟล์ $fileNum/${items.size} — แตะเพื่อส่งต่อ", 0, 0, false)
                return
            }
        }

        val summary = buildString {
            append("ส่งเสร็จสมบูรณ์ ${completed - skipped}/${items.size} ไฟล์")
            if (skipped > 0) append(" (ข้ามที่มีแล้ว $skipped)")
            if (failed > 0) append(" (อ่านไม่ได้ $failed)")
        }
        TransferStateBus.update(
            TransferState(
                active = false,
                totalFiles = items.size,
                currentIndex = items.size,
                completedFiles = completed,
                skippedFiles = skipped,
                failedFiles = failed,
                statusText = summary,
                doneAll = true
            )
        )
        updateNotification("$summary ✓", 100, 100, false)
    }

    private class InsufficientStorageException(val freeBytes: Long) : IOException("Insufficient storage")
    private class FileReadException(msg: String) : IOException(msg)

    // Returns true if skipped (already existed on PC with same size)
    private fun uploadOneFile(
        baseUrl: String,
        item: TransferItem,
        fileNum: Int,
        totalFiles: Int,
        completedSoFar: Int,
        skippedSoFar: Int,
        failedSoFar: Int,
        skipExisting: Boolean
    ): Boolean {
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

        // 1. Init (or auto-skip / auto-resume!)
        val initResp = postJsonWithRetry("$baseUrl/api/uploads/init", initJson.toString())
        if (initResp.optBoolean("skipped", false)) {
            return true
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
        pfd.use { descriptor ->
            FileInputStream(descriptor.fileDescriptor).use { fis ->
                val channel = fis.channel
                var retries = 0
                var lastNotifTime = 0L

                while (offset < item.size) {
                    if (cancelled.get()) return false

                    val toSend = minOf(chunkSize.toLong(), item.size - offset).toInt()
                    val t0 = System.nanoTime()

                    try {
                        channel.position(offset)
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
                                while (remaining > 0) {
                                    if (cancelled.get()) {
                                        conn.disconnect()
                                        return false
                                    }
                                    val want = minOf(buf.size, remaining)
                                    val n = fis.read(buf, 0, want)
                                    if (n <= 0) throw IOException("Unexpected EOF at offset $offset")
                                    out.write(buf, 0, n)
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
                            TransferStateBus.update(
                                TransferState(
                                    active = true,
                                    totalFiles = totalFiles,
                                    currentIndex = fileNum,
                                    completedFiles = completedSoFar,
                                    skippedFiles = skippedSoFar,
                                    failedFiles = failedSoFar,
                                    currentFileName = displayName,
                                    fileBytesSent = offset,
                                    fileTotalBytes = item.size,
                                    speedBps = speedBps,
                                    resumed = resumed,
                                    retries = 0,
                                    statusText = "ไฟล์ $fileNum/$totalFiles$skipNote • $filePct% • ${formatSpeed(speedBps)}"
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
                        if (cancelled.get()) return false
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
                            return false
                        }
                        queryServerOffset(baseUrl, uploadId)?.let { srvOff ->
                            offset = srvOff
                        }
                    }
                }
            }
        }

        // 3. Complete (renames .part -> final filename on PC, 100% exFAT safe!)
        postJsonWithRetry("$baseUrl/api/uploads/$uploadId/complete", "{}")
        return false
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
            readTimeout = 20000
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
