package com.lanbeam.app

import android.content.Context
import android.media.MediaScannerConnection
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.os.StatFs
import android.provider.DocumentsContract
import android.provider.MediaStore
import android.util.Log
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.util.UUID

data class TrashEntry(
    val id: String,
    val displayName: String,
    val originalPath: String,
    val trashFileName: String,
    val size: Long,
    val trashedAt: Long,
    val sha256: String = ""
)

data class TrashSummary(
    val count: Int,
    val usedBytes: Long,
    val quotaBytes: Long,
    val remainingQuotaBytes: Long,
    val freeStorageBytes: Long
)

enum class TrashOutcome {
    TRASHED,
    DELETED_PERMANENTLY,
    TRASH_FULL_KEPT,
    NEEDS_MEDIASTORE_TRASH,
    FAILED
}

data class TrashActionResult(
    val outcome: TrashOutcome,
    val message: String,
    val mediaStoreUri: Uri? = null
)

object TrashManager {
    private const val TAG = "LanBeamTrash"
    private const val PREFS = "lanbeam_prefs"
    private const val KEY_QUOTA_GB = "trash_quota_gb"
    private const val DEFAULT_QUOTA_GB = 10L
    private const val TRASH_DIR_NAME = "LanBeam_Trash"
    private const val INDEX_FILE_NAME = "trash_index.json"
    private val lock = Any()

    fun hasAllFilesAccess(): Boolean {
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            Environment.isExternalStorageManager()
        } else {
            true
        }
    }

    fun getQuotaGb(ctx: Context): Long {
        return ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .getLong(KEY_QUOTA_GB, DEFAULT_QUOTA_GB)
            .coerceAtLeast(1L)
    }

    fun setQuotaGb(ctx: Context, gb: Long) {
        ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putLong(KEY_QUOTA_GB, gb.coerceAtLeast(1L))
            .apply()
    }

    fun trashDir(): File {
        val dir = File(Environment.getExternalStorageDirectory(), TRASH_DIR_NAME)
        if (!dir.exists()) {
            dir.mkdirs()
        }
        val nomedia = File(dir, ".nomedia")
        if (dir.exists() && !nomedia.exists()) {
            try { nomedia.createNewFile() } catch (_: Exception) {}
        }
        return dir
    }

    private fun indexFile(): File = File(trashDir(), INDEX_FILE_NAME)

    fun listEntries(): List<TrashEntry> = synchronized(lock) {
        if (!hasAllFilesAccess()) return emptyList()
        val dir = trashDir()
        val idx = indexFile()
        val out = ArrayList<TrashEntry>()
        if (idx.exists()) {
            try {
                val arr = JSONArray(idx.readText(Charsets.UTF_8))
                for (i in 0 until arr.length()) {
                    val o = arr.optJSONObject(i) ?: continue
                    val tf = o.optString("trashFileName")
                    val f = File(dir, tf)
                    if (!f.exists()) continue
                    out.add(
                        TrashEntry(
                            id = o.optString("id"),
                            displayName = o.optString("displayName"),
                            originalPath = o.optString("originalPath"),
                            trashFileName = tf,
                            size = f.length(),
                            trashedAt = o.optLong("trashedAt", f.lastModified()),
                            sha256 = o.optString("sha256", "")
                        )
                    )
                }
            } catch (e: Exception) {
                Log.w(TAG, "Read trash index failed: ${e.message}")
            }
        }
        out.sortByDescending { it.trashedAt }
        out
    }

    private fun saveEntriesLocked(entries: List<TrashEntry>) {
        try {
            val arr = JSONArray()
            for (e in entries) {
                arr.put(JSONObject().apply {
                    put("id", e.id)
                    put("displayName", e.displayName)
                    put("originalPath", e.originalPath)
                    put("trashFileName", e.trashFileName)
                    put("size", e.size)
                    put("trashedAt", e.trashedAt)
                    put("sha256", e.sha256)
                })
            }
            indexFile().writeText(arr.toString(), Charsets.UTF_8)
        } catch (e: Exception) {
            Log.w(TAG, "Write trash index failed: ${e.message}")
        }
    }

    fun getSummary(ctx: Context): TrashSummary {
        val entries = listEntries()
        val used = entries.sumOf { it.size }
        val quotaBytes = getQuotaGb(ctx) * 1024L * 1024L * 1024L
        val rem = (quotaBytes - used).coerceAtLeast(0L)
        val freeStorage = try {
            StatFs(Environment.getExternalStorageDirectory().absolutePath).availableBytes
        } catch (_: Exception) { 0L }
        return TrashSummary(entries.size, used, quotaBytes, rem, freeStorage)
    }

    /**
     * Resolves a content:// or file:// URI to a real File path on primary external storage
     * so we can perform an instant atomic rename into LanBeam_Trash when All Files Access is granted.
     */
    fun resolveRealFile(ctx: Context, uri: Uri): File? {
        if (uri.scheme == "file") {
            val p = uri.path ?: return null
            val f = File(p)
            return if (f.exists()) f else null
        }

        // 1. SAF ExternalStorageProvider (covers both ACTION_OPEN_DOCUMENT and ACTION_OPEN_DOCUMENT_TREE!)
        if (uri.authority == "com.android.externalstorage.documents") {
            try {
                val docId = DocumentsContract.getDocumentId(uri)
                val split = docId.split(":", limit = 2)
                if (split.size == 2) {
                    val vol = split[0]
                    val rel = split[1]
                    if (vol.equals("primary", ignoreCase = true)) {
                        val f = File(Environment.getExternalStorageDirectory(), rel)
                        if (f.exists()) return f
                    } else {
                        val sd = File("/storage/$vol/$rel")
                        if (sd.exists()) return sd
                    }
                }
            } catch (_: Exception) {}
        }

        // 2. MediaStore URI (Gallery / Vivo Album / Files Share Sheet)
        if (uri.authority == "media" || uri.toString().startsWith("content://media/")) {
            try {
                ctx.contentResolver.query(
                    uri,
                    arrayOf(MediaStore.MediaColumns.DATA),
                    null, null, null
                )?.use { c ->
                    if (c.moveToFirst() && !c.isNull(0)) {
                        val p = c.getString(0)
                        if (!p.isNullOrBlank()) {
                            val f = File(p)
                            if (f.exists()) return f
                        }
                    }
                }
            } catch (_: Exception) {}
        }

        // 3. Downloads provider or generic _data column fallback
        try {
            ctx.contentResolver.query(uri, arrayOf("_data"), null, null, null)?.use { c ->
                if (c.moveToFirst() && !c.isNull(0)) {
                    val p = c.getString(0)
                    if (!p.isNullOrBlank()) {
                        val f = File(p)
                        if (f.exists()) return f
                    }
                }
            }
        } catch (_: Exception) {}

        return null
    }

    fun isMediaStoreUri(uri: Uri): Boolean {
        return uri.authority == "media" || uri.toString().startsWith("content://media/")
    }

    /**
     * Moves a verified source file into LanBeam_Trash (instant rename).
     * If Trash quota is exceeded (Trash full):
     *   - If allowPermanentFallback == true -> permanently deletes source file.
     *   - Otherwise -> keeps source file untouched and returns TRASH_FULL_KEPT.
     */
    fun trashOrDeleteSource(
        ctx: Context,
        uri: Uri,
        displayName: String,
        sizeBytes: Long,
        sha256: String,
        allowPermanentFallback: Boolean
    ): TrashActionResult {
        val realFile = if (hasAllFilesAccess()) resolveRealFile(ctx, uri) else null

        if (realFile != null && realFile.exists()) {
            val actualSize = realFile.length().coerceAtLeast(sizeBytes)
            val summary = getSummary(ctx)
            val fitsQuota = actualSize <= summary.remainingQuotaBytes

            if (fitsQuota) {
                val moved = moveRealFileToTrash(ctx, realFile, displayName, actualSize, sha256)
                if (moved) {
                    return TrashActionResult(TrashOutcome.TRASHED, "ย้ายลงถังขยะ LanBeam แล้ว")
                }
            }

            // Trash quota full or cross-volume rename failed
            if (allowPermanentFallback) {
                val deleted = try { realFile.delete() } catch (_: Exception) { false }
                if (deleted) {
                    notifyMediaRemoved(ctx, realFile.absolutePath)
                    return TrashActionResult(TrashOutcome.DELETED_PERMANENTLY, "ลบถาวรแล้ว (ถังขยะเต็ม — ยอมรับความเสี่ยง)")
                }
                return TrashActionResult(TrashOutcome.FAILED, "ลบไฟล์ถาวรไม่สำเร็จ")
            }

            return TrashActionResult(
                TrashOutcome.TRASH_FULL_KEPT,
                "ถังขยะ LanBeam เต็ม (เหลือ ${formatBytes(summary.remainingQuotaBytes)}) — เก็บไฟล์ไว้ไม่ลบถาวร"
            )
        }

        // Fallback when All Files Access is not granted or URI cannot be resolved to a File path
        if (isMediaStoreUri(uri)) {
            return TrashActionResult(
                TrashOutcome.NEEDS_MEDIASTORE_TRASH,
                "รอย้ายลงถังขยะระบบ (MediaStore)",
                mediaStoreUri = uri
            )
        }

        // SAF Document URI without real path has no trash API — only permanent delete if user explicitly accepted risk
        if (allowPermanentFallback) {
            return try {
                val ok = DocumentsContract.deleteDocument(ctx.contentResolver, uri)
                if (ok) TrashActionResult(TrashOutcome.DELETED_PERMANENTLY, "ลบถาวรผ่าน SAF แล้ว (ยอมรับความเสี่ยง)")
                else TrashActionResult(TrashOutcome.FAILED, "ไม่สามารถลบไฟล์ผ่าน SAF ได้")
            } catch (e: Exception) {
                TrashActionResult(TrashOutcome.FAILED, "ลบผ่าน SAF ไม่สำเร็จ: ${e.message}")
            }
        }

        return TrashActionResult(
            TrashOutcome.TRASH_FULL_KEPT,
            "ย้ายลงถังขยะไม่ได้ (กรุณาเปิดสิทธิ์ All Files Access หรือกดยอมรับความเสี่ยงลบถาวร)"
        )
    }

    private fun moveRealFileToTrash(
        ctx: Context,
        srcFile: File,
        displayName: String,
        size: Long,
        sha256: String
    ): Boolean = synchronized(lock) {
        val dir = trashDir()
        if (!dir.exists() && !dir.mkdirs()) return false
        val id = UUID.randomUUID().toString().substring(0, 12)
        val safeName = displayName.replace(Regex("[/\\\\:*?\"<>|]"), "_")
        val trashName = "${id}_${safeName}"
        val dst = File(dir, trashName)

        // Instant atomic rename on same volume (even for 30+ GB videos!)
        val ok = srcFile.renameTo(dst)
        if (!ok) {
            return false
        }

        val entries = listEntries().toMutableList()
        entries.add(
            0,
            TrashEntry(
                id = id,
                displayName = displayName,
                originalPath = srcFile.absolutePath,
                trashFileName = trashName,
                size = size,
                trashedAt = System.currentTimeMillis(),
                sha256 = sha256
            )
        )
        saveEntriesLocked(entries)
        notifyMediaRemoved(ctx, srcFile.absolutePath)
        true
    }

    fun restoreEntry(ctx: Context, id: String): Pair<Boolean, String> = synchronized(lock) {
        val entries = listEntries().toMutableList()
        val idx = entries.indexOfFirst { it.id == id }
        if (idx < 0) return false to "ไม่พบไฟล์ในถังขยะ"
        val e = entries[idx]
        val src = File(trashDir(), e.trashFileName)
        if (!src.exists()) {
            entries.removeAt(idx)
            saveEntriesLocked(entries)
            return false to "ไฟล์ถูกลบออกไปแล้ว"
        }
        var target = File(e.originalPath)
        target.parentFile?.mkdirs()
        if (target.exists()) {
            val base = target.nameWithoutExtension
            val ext = target.extension
            val suffix = if (ext.isNotEmpty()) ".$ext" else ""
            target = File(target.parentFile, "${base}_restored_${System.currentTimeMillis() % 10000}$suffix")
        }
        val ok = src.renameTo(target)
        if (!ok) return false to "ย้ายไฟล์กลับไม่สำเร็จ"
        entries.removeAt(idx)
        saveEntriesLocked(entries)
        MediaScannerConnection.scanFile(ctx, arrayOf(target.absolutePath), null, null)
        true to "กู้คืนไปที่ ${target.absolutePath} แล้ว"
    }

    fun deleteEntryPermanently(id: String): Boolean = synchronized(lock) {
        val entries = listEntries().toMutableList()
        val idx = entries.indexOfFirst { it.id == id }
        if (idx < 0) return false
        val e = entries[idx]
        val f = File(trashDir(), e.trashFileName)
        if (f.exists()) f.delete()
        entries.removeAt(idx)
        saveEntriesLocked(entries)
        true
    }

    fun emptyTrash(): Int = synchronized(lock) {
        val entries = listEntries()
        var deleted = 0
        val dir = trashDir()
        for (e in entries) {
            val f = File(dir, e.trashFileName)
            if (!f.exists() || f.delete()) deleted++
        }
        saveEntriesLocked(emptyList())
        deleted
    }

    private fun notifyMediaRemoved(ctx: Context, oldPath: String) {
        try {
            MediaScannerConnection.scanFile(ctx, arrayOf(oldPath), null, null)
        } catch (_: Exception) {}
    }

    fun formatBytes(b: Long): String {
        val gb = b.toDouble() / (1024.0 * 1024.0 * 1024.0)
        return if (gb >= 1.0) String.format("%.2f GB", gb)
        else String.format("%.1f MB", b.toDouble() / (1024.0 * 1024.0))
    }
}
