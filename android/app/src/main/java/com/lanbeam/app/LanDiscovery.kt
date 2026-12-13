package com.lanbeam.app

import android.util.Log
import org.json.JSONObject
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.HttpURLConnection
import java.net.Inet4Address
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.URL

data class PeerPC(
    val name: String,
    val ip: String,
    val port: Int,
    val destDir: String,
    val freeBytes: Long,
    val fileSystem: String
) {
    val baseUrl: String get() = "http://$ip:$port"
}

object LanDiscovery {
    private const val TAG = "LanBeamDiscovery"
    private const val DISCOVERY_PORT = 47891
    private const val DISCOVER_MAGIC = "LANBEAM_DISCOVER_V1"

    fun discover(lastKnownIp: String?, lastKnownPort: Int = 8765, timeoutMs: Int = 1500): List<PeerPC> {
        val found = LinkedHashMap<String, PeerPC>()

        // 1. Fast UDP IPv4 broadcast discovery (zero IPv6 / zero mDNS)
        var sock: DatagramSocket? = null
        try {
            sock = DatagramSocket()
            sock.broadcast = true
            sock.soTimeout = 450

            val reqBytes = DISCOVER_MAGIC.toByteArray(Charsets.UTF_8)
            val targets = LinkedHashSet<InetAddress>()
            targets.add(InetAddress.getByName("255.255.255.255"))

            // Also send to subnet broadcast(s) of active IPv4 interfaces
            try {
                val ifaces = NetworkInterface.getNetworkInterfaces()
                while (ifaces != null && ifaces.hasMoreElements()) {
                    val ni = ifaces.nextElement()
                    if (!ni.isUp || ni.isLoopback) continue
                    for (ia in ni.interfaceAddresses) {
                        val bcast = ia.broadcast
                        if (bcast is Inet4Address) {
                            targets.add(bcast)
                        }
                    }
                }
            } catch (_: Exception) {}

            // Unicast UDP probe to last known IP as well
            if (!lastKnownIp.isNullOrBlank()) {
                try {
                    targets.add(InetAddress.getByName(lastKnownIp))
                } catch (_: Exception) {}
            }

            for (addr in targets) {
                try {
                    sock.send(DatagramPacket(reqBytes, reqBytes.size, addr, DISCOVERY_PORT))
                } catch (_: Exception) {}
            }

            val deadline = System.currentTimeMillis() + timeoutMs
            val buf = ByteArray(2048)
            while (System.currentTimeMillis() < deadline) {
                try {
                    val pkt = DatagramPacket(buf, buf.size)
                    sock.receive(pkt)
                    val txt = String(pkt.data, 0, pkt.length, Charsets.UTF_8).trim()
                    val obj = JSONObject(txt)
                    if (obj.optString("type") == "LANBEAM_OFFER_V1") {
                        val ip = obj.optString("ip").ifBlank { pkt.address.hostAddress ?: "" }
                        val port = obj.optInt("port", 8765)
                        if (ip.isNotBlank()) {
                            found["$ip:$port"] = PeerPC(
                                name = obj.optString("name", "PC"),
                                ip = ip,
                                port = port,
                                destDir = obj.optString("destDir", ""),
                                freeBytes = obj.optLong("freeBytes", 0L),
                                fileSystem = obj.optString("fileSystem", "")
                            )
                        }
                    }
                } catch (_: Exception) {
                    if (found.isNotEmpty()) break
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "UDP discovery error: ${e.message}")
        } finally {
            try { sock?.close() } catch (_: Exception) {}
        }

        // 2. Fallback HTTP IPv4 direct probe to last known IP if UDP broadcast was filtered by router
        if (found.isEmpty() && !lastKnownIp.isNullOrBlank()) {
            probeHttp(lastKnownIp, lastKnownPort)?.let {
                found["${it.ip}:${it.port}"] = it
            }
        }

        return found.values.toList()
    }

    fun probeHttp(ip: String, port: Int): PeerPC? {
        var conn: HttpURLConnection? = null
        return try {
            val url = URL("http://$ip:$port/api/info")
            conn = (url.openConnection() as HttpURLConnection).apply {
                requestMethod = "GET"
                connectTimeout = 1500
                readTimeout = 2000
            }
            if (conn.responseCode != 200) return null
            val body = conn.inputStream.bufferedReader(Charsets.UTF_8).readText()
            val obj = JSONObject(body)
            PeerPC(
                name = obj.optString("deviceName", "PC"),
                ip = ip,
                port = port,
                destDir = obj.optString("destDir", ""),
                freeBytes = obj.optLong("destFreeBytes", 0L),
                fileSystem = obj.optString("destFs", "")
            )
        } catch (e: Exception) {
            Log.w(TAG, "HTTP probe $ip:$port failed: ${e.message}")
            null
        } finally {
            conn?.disconnect()
        }
    }
}
