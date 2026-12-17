package com.lanbeam.app

import android.content.Context
import org.json.JSONArray
import org.json.JSONObject

data class DeleteFilter(
    val excludeExtensions: Set<String> = emptySet(),
    val includeExtensions: Set<String> = emptySet(),
    val excludeKeywords: Set<String> = emptySet(),
    val minSizeMb: Long = 0L,
    val excludedUris: Set<String> = emptySet()
) {
    data class Decision(val allowDelete: Boolean, val reason: String = "")

    fun evaluate(fileName: String, subDir: String, sizeBytes: Long, uriStr: String): Decision {
        if (uriStr in excludedUris) {
            return Decision(false, "ยกเว้นไว้ไม่ลบ (รายไฟล์)")
        }
        val dot = fileName.lastIndexOf('.')
        val ext = if (dot >= 0 && dot < fileName.length - 1) fileName.substring(dot + 1).lowercase() else ""
        val lowerPath = if (subDir.isNotBlank()) "$subDir/$fileName".lowercase() else fileName.lowercase()

        if (ext.isNotEmpty() && ext in excludeExtensions) {
            return Decision(false, "ติดฟิลเตอร์ยกเว้น .$ext")
        }
        if (includeExtensions.isNotEmpty() && ext !in includeExtensions) {
            return Decision(false, "ไม่อยู่ในนามสกุลที่ลบ (.$ext)")
        }
        for (kw in excludeKeywords) {
            if (kw.isNotBlank() && lowerPath.contains(kw)) {
                return Decision(false, "ติดฟิลเตอร์คำว่า \"$kw\"")
            }
        }
        if (minSizeMb > 0L) {
            val minBytes = minSizeMb * 1024L * 1024L
            if (sizeBytes < minBytes) {
                return Decision(false, "ขนาดเล็กกว่า $minSizeMb MB")
            }
        }
        return Decision(true, "")
    }

    fun isActive(): Boolean =
        excludeExtensions.isNotEmpty() || includeExtensions.isNotEmpty() ||
            excludeKeywords.isNotEmpty() || minSizeMb > 0L || excludedUris.isNotEmpty()

    fun summaryText(): String {
        val parts = ArrayList<String>()
        if (excludeExtensions.isNotEmpty()) parts.add("ไม่ลบ .${excludeExtensions.joinToString("/.")}")
        if (includeExtensions.isNotEmpty()) parts.add("ลบเฉพาะ .${includeExtensions.joinToString("/.")}")
        if (excludeKeywords.isNotEmpty()) parts.add("ไม่ลบคำว่า ${excludeKeywords.joinToString(",")}")
        if (minSizeMb > 0L) parts.add("ลบเฉพาะ >= $minSizeMb MB")
        if (excludedUris.isNotEmpty()) parts.add("ยกเว้นรายไฟล์ ${excludedUris.size} รายการ")
        return if (parts.isEmpty()) "ยังไม่ได้ตั้งฟิลเตอร์ (ลบทุกไฟล์ที่ส่งผ่าน)" else parts.joinToString(" • ")
    }

    fun toJsonString(): String {
        val obj = JSONObject()
        obj.put("excludeExtensions", JSONArray(excludeExtensions.toList()))
        obj.put("includeExtensions", JSONArray(includeExtensions.toList()))
        obj.put("excludeKeywords", JSONArray(excludeKeywords.toList()))
        obj.put("minSizeMb", minSizeMb)
        obj.put("excludedUris", JSONArray(excludedUris.toList()))
        return obj.toString()
    }

    companion object {
        private const val PREFS = "lanbeam_prefs"
        private const val KEY_FILTER_JSON = "delete_filter_json"

        fun parseCsv(raw: String, stripDot: Boolean): Set<String> {
            return raw.split(',', ';', ' ', '\n', '\t')
                .map { it.trim().lowercase().let { s -> if (stripDot) s.removePrefix(".") else s } }
                .filter { it.isNotEmpty() }
                .toSet()
        }

        fun fromJsonString(raw: String?): DeleteFilter {
            if (raw.isNullOrBlank()) return DeleteFilter()
            return try {
                val obj = JSONObject(raw)
                fun readSet(key: String): Set<String> {
                    val arr = obj.optJSONArray(key) ?: return emptySet()
                    val out = LinkedHashSet<String>()
                    for (i in 0 until arr.length()) {
                        val s = arr.optString(i).trim()
                        if (s.isNotEmpty()) out.add(s)
                    }
                    return out
                }
                DeleteFilter(
                    excludeExtensions = readSet("excludeExtensions"),
                    includeExtensions = readSet("includeExtensions"),
                    excludeKeywords = readSet("excludeKeywords"),
                    minSizeMb = obj.optLong("minSizeMb", 0L).coerceAtLeast(0L),
                    excludedUris = readSet("excludedUris")
                )
            } catch (_: Exception) {
                DeleteFilter()
            }
        }

        fun load(ctx: Context): DeleteFilter {
            val raw = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getString(KEY_FILTER_JSON, null)
            return fromJsonString(raw)
        }

        fun save(ctx: Context, filter: DeleteFilter) {
            ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
                .putString(KEY_FILTER_JSON, filter.toJsonString())
                .apply()
        }
    }
}
