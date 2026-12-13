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
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.atomic.AtomicBoolean

data class TransferState(
    val active: Boolean = false,
    val totalFiles: Int = 0,
    val currentIndex: Int = 0,
    val completedFiles: Int = 0,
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
        const val EXTRA_HOST = "host"
        const val EXTRA_PORT = "port"
        private const val DEFAULT_CHUNK_SIZE = 4 * 1024 * 1024 // 4 MiB
        private const val IO_BUF_SIZE = 256 * 1024 // 256 KiB
        private const val MAX_RETRIES = 15
    }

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
                    statusText = "ยกเลิกการส่งแล้ว"
                )
            )
            stopSelf()
            return START_NOT_STICKY
        }

        val host = intent?.getStringExtra(EXTRA_HOST) ?: return START_NOT_STICKY
        val port = intent.getIntExtra(EXTRA_PORT, 8765)
        @Suppress("DEPRECATION")
        val uris = intent.getParcelableArrayListExtra<Uri>(EXTRA_URIS)
        if (uris.isNullOrEmpty()) {
            stopSelf()
            return START_NOT_STICKY
        }

        cancelled.set(false)
        val notif = buildNotification("เตรียมส่ง ${uris.size} ไฟล์ไปยัง $host...", 0, 100, true)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC)
        } else {
            startForeground(NOTIF_ID, notif)
        }

        acquireLocks()

        workerThread?.interrupt()
        workerThread = Thread {
            try {
                runBatchUpload(host, port, uris)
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
                acquire(60 * 60 * 1000L) // up to 1 hour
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

    private data class FileMeta(val name: String, val size: Long, val lastModified: Long)

    private fun resolveMeta(uri: Uri): FileMeta {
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
        return FileMeta(name, size.coerceAtLeast(0L), lastMod)
    }

    private fun runBatchUpload(host: String, port: Int, uris: List<Uri>) {
        val baseUrl = "http://$host:$port"
        var completed = 0

        for ((idx, uri) in uris.withIndex()) {
            if (cancelled.get()) return
            val meta = resolveMeta(uri)
            val fileNum = idx + 1
            Log.i(TAG, "Starting [$fileNum/${uris.size}] ${meta.name} (${meta.size} bytes) -> $baseUrl")

            TransferStateBus.update(
                TransferState(
                    active = true,
                    totalFiles = uris.size,
                    currentIndex = fileNum,
                    completedFiles = completed,
                    currentFileName = meta.name,
                    fileBytesSent = 0,
                    fileTotalBytes = meta.size,
                    statusText = "กำลังเตรียมไฟล์ $fileNum/${uris.size}: ${meta.name}"
                )
            )
            updateNotification("กำลังส่ง ($fileNum/${uris.size}) ${meta.name}", 0, 100, false)

            try {
                uploadOneFile(baseUrl, uri, meta, fileNum, uris.size, completed)
                completed++
            } catch (e: InsufficientStorageException) {
                val msg = "พื้นที่ไดรฟ์ปลายทางบน PC ไม่พอ! (เหลือ ${formatBytes(e.freeBytes)})"
                Log.w(TAG, msg)
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = uris.size,
                        currentIndex = fileNum,
                        completedFiles = completed,
                        currentFileName = meta.name,
                        fileTotalBytes = meta.size,
                        statusText = "ส่งไม่สำเร็จ",
                        errorText = msg
                    )
                )
                updateNotification("พื้นที่บน PC ไม่พอ (${formatBytes(e.freeBytes)})", 0, 0, false)
                return
            } catch (e: Exception) {
                if (cancelled.get()) return
                val msg = e.message ?: e.javaClass.simpleName
                Log.w(TAG, "Upload failed for ${meta.name}: $msg")
                TransferStateBus.update(
                    TransferState(
                        active = false,
                        totalFiles = uris.size,
                        currentIndex = fileNum,
                        completedFiles = completed,
                        currentFileName = meta.name,
                        fileTotalBytes = meta.size,
                        statusText = "หยุดกลางทาง (ส่งไฟล์เดิมซ้ำเพื่อต่อจากจุดเดิมได้)",
                        errorText = msg
                    )
                )
                updateNotification("ส่งไม่สำเร็จ: ${meta.name} — แตะเพื่อลองต่อจุดเดิม", 0, 0, false)
                return
            }
        }

        TransferStateBus.update(
            TransferState(
                active = false,
                totalFiles = uris.size,
                currentIndex = uris.size,
                completedFiles = completed,
                statusText = "ส่งเสร็จสมบูรณ์ครบทั้ง $completed ไฟล์!",
                doneAll = true
            )
        )
        updateNotification("ส่งเสร็จครบ $completed ไฟล์แล้ว ✓", 100, 100, false)
    }

    private class InsufficientStorageException(val freeBytes: Long) : IOException("Insufficient storage")

    private fun uploadOneFile(
        baseUrl: String,
        uri: Uri,
        meta: FileMeta,
        fileNum: Int,
        totalFiles: Int,
        completedSoFar: Int
    ) {
        val fingerprint = "${meta.name}|${meta.size}|${meta.lastModified}"
        val initJson = JSONObject().apply {
            put("fileName", meta.name)
            put("fileSize", meta.size)
            put("lastModified", meta.lastModified)
            put("fingerprint", fingerprint)
            put("source", "${Build.MANUFACTURER} ${Build.MODEL}")
        }

        // 1. Init (or auto-resume if partial exists on PC!)
        val initResp = postJson("$baseUrl/api/uploads/init", initJson.toString())
        val uploadId = initResp.getString("uploadId")
        var offset = initResp.optLong("offset", 0L)
        val chunkSize = initResp.optInt("chunkSize", DEFAULT_CHUNK_SIZE).coerceAtLeast(1024 * 1024)
        val resumed = initResp.optBoolean("resumed", false)

        val pfd = contentResolver.openFileDescriptor(uri, "r")
            ?: throw IOException("เปิดอ่านไฟล์ไม่ได้: ${meta.name}")

        val buf = ByteArray(IO_BUF_SIZE)
        pfd.use { descriptor ->
            FileInputStream(descriptor.fileDescriptor).use { fis ->
                val channel = fis.channel
                var retries = 0
                var lastNotifTime = 0L

                while (offset < meta.size) {
                    if (cancelled.get()) return

                    val toSend = minOf(chunkSize.toLong(), meta.size - offset).toInt()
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
                                        return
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

                            val pct = if (meta.size > 0) ((offset * 100L) / meta.size).toInt().coerceIn(0, 100) else 100
                            TransferStateBus.update(
                                TransferState(
                                    active = true,
                                    totalFiles = totalFiles,
                                    currentIndex = fileNum,
                                    completedFiles = completedSoFar,
                                    currentFileName = meta.name,
                                    fileBytesSent = offset,
                                    fileTotalBytes = meta.size,
                                    speedBps = speedBps,
                                    resumed = resumed,
                                    retries = 0,
                                    statusText = "กำลังส่ง ($fileNum/$totalFiles) $pct% • ${formatSpeed(speedBps)}"
                                )
                            )

                            val now = System.currentTimeMillis()
                            if (now - lastNotifTime > 400 || offset >= meta.size) {
                                lastNotifTime = now
                                updateNotification(
                                    "($fileNum/$totalFiles) ${meta.name} • $pct% • ${formatSpeed(speedBps)}",
                                    pct, 100, false
                                )
                            }
                        } finally {
                            conn.disconnect()
                        }
                    } catch (e: Exception) {
                        if (cancelled.get()) return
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
                            return
                        }
                        // Query exact receivedBytes on server before resuming
                        queryServerOffset(baseUrl, uploadId)?.let { srvOff ->
                            offset = srvOff
                        }
                    }
                }
            }
        }

        // 3. Complete (renames .part -> final filename on PC, 100% exFAT safe!)
        postJson("$baseUrl/api/uploads/$uploadId/complete", "{}")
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
