package com.lanbeam.app

import android.util.Base64
import android.util.Log
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

data class BeaconPayload(
    val url: String,
    val name: String,
    val deviceId: String,
    val lanIp: String,
    val port: Int,
    val provider: String,
    val ts: Long
)

/**
 * End-to-End encrypted (AES-256-GCM) remote endpoint resolver matching Go internal/beacon bit-for-bit.
 * The public relay (ntfy.sh) only sees random ciphertext under an unguessable 128-bit topic hash.
 */
object RemoteBeacon {
    private const val TAG = "LanBeamBeacon"
    private const val RELAY_BASE = "https://ntfy.sh"
    private const val CIPHER_PREFIX = "LB1:"

    fun topicName(deviceId: String, token: String): String {
        val digest = sha256("lanbeam-beacon-topic-v1:$deviceId:$token")
        return "lb1-" + toHex(digest, 16)
    }

    private fun deriveKey(deviceId: String, token: String): ByteArray {
        return sha256("lanbeam-beacon-key-v1:$deviceId:$token")
    }

    private fun sha256(input: String): ByteArray {
        return MessageDigest.getInstance("SHA-256").digest(input.toByteArray(Charsets.UTF_8))
    }

    private fun toHex(bytes: ByteArray, count: Int): String {
        val hex = "0123456789abcdef"
        val sb = StringBuilder(count * 2)
        for (i in 0 until minOf(count, bytes.size)) {
            val v = bytes[i].toInt() and 0xFF
            sb.append(hex[v ushr 4])
            sb.append(hex[v and 0x0F])
        }
        return sb.toString()
    }

    fun decryptPayload(deviceId: String, token: String, encoded: String): BeaconPayload? {
        val trimmed = encoded.trim()
        if (!trimmed.startsWith(CIPHER_PREFIX)) return null
        return try {
            val b64 = trimmed.removePrefix(CIPHER_PREFIX)
            val data = Base64.decode(b64, Base64.URL_SAFE or Base64.NO_PADDING or Base64.NO_WRAP)
            if (data.size < 12 + 16) return null
            val nonce = data.copyOfRange(0, 12)
            val ct = data.copyOfRange(12, data.size)

            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            val keySpec = SecretKeySpec(deriveKey(deviceId, token), "AES")
            cipher.init(Cipher.DECRYPT_MODE, keySpec, GCMParameterSpec(128, nonce))
            cipher.updateAAD(deviceId.toByteArray(Charsets.UTF_8))
            val plain = cipher.doFinal(ct)

            val obj = JSONObject(String(plain, Charsets.UTF_8))
            val payloadDevId = obj.optString("deviceId", "")
            if (payloadDevId.isNotBlank() && payloadDevId != deviceId) return null

            BeaconPayload(
                url = obj.optString("url", "").trim(),
                name = obj.optString("name", "PC"),
                deviceId = payloadDevId.ifBlank { deviceId },
                lanIp = obj.optString("lanIp", ""),
                port = obj.optInt("port", 8765),
                provider = obj.optString("provider", "Cloudflare"),
                ts = obj.optLong("ts", 0L)
            )
        } catch (e: Exception) {
            Log.w(TAG, "Beacon decrypt skipped: ${e.message}")
            null
        }
    }

    /**
     * Polls the unguessable topic for the newest valid AES-256-GCM encrypted endpoint announcement.
     * Returns null if no beacon exists or if the newest announcement explicitly cleared the URL (tunnel stopped).
     */
    fun resolveLatest(deviceId: String, token: String, timeoutMs: Int = 4500): BeaconPayload? {
        if (deviceId.isBlank() || token.isBlank()) return null
        var conn: HttpURLConnection? = null
        return try {
            val topic = topicName(deviceId, token)
            val url = URL("$RELAY_BASE/$topic/json?poll=1&since=all")
            conn = (url.openConnection() as HttpURLConnection).apply {
                requestMethod = "GET"
                connectTimeout = timeoutMs
                readTimeout = timeoutMs
                setRequestProperty("User-Agent", "LanBeam-Beacon/1.4")
            }
            if (conn.responseCode !in 200..299) return null

            var latest: BeaconPayload? = null
            conn.inputStream.bufferedReader(Charsets.UTF_8).useLines { lines ->
                for (rawLine in lines) {
                    val line = rawLine.trim()
                    if (line.isEmpty()) continue
                    try {
                        val ev = JSONObject(line)
                        if (ev.optString("event") != "message") continue
                        val msg = ev.optString("message", "")
                        if (!msg.startsWith(CIPHER_PREFIX)) continue
                        val p = decryptPayload(deviceId, token, msg) ?: continue
                        if (latest == null || p.ts >= latest!!.ts) {
                            latest = p
                        }
                    } catch (_: Exception) {}
                }
            }
            val best = latest ?: return null
            if (best.url.isBlank()) null else best
        } catch (e: Exception) {
            Log.w(TAG, "Beacon resolve failed: ${e.message}")
            null
        } finally {
            conn?.disconnect()
        }
    }
}
