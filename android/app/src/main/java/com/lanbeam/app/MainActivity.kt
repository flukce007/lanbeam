package com.lanbeam.app

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.OpenableColumns
import android.text.InputType
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.ScrollView
import android.widget.TextView

class MainActivity : Activity() {
    companion object {
        private const val REQ_PICK_FILES = 101
        private const val REQ_NOTIF_PERM = 102
        private const val PREFS_NAME = "lanbeam_prefs"
        private const val KEY_LAST_IP = "last_ip"
        private const val KEY_LAST_PORT = "last_port"
    }

    private val selectedUris = ArrayList<Uri>()
    private var selectedPeer: PeerPC? = null

    private lateinit var filesSummaryTv: TextView
    private lateinit var peerStatusTv: TextView
    private lateinit var peerDestTv: TextView
    private lateinit var ipInput: EditText
    private lateinit var portInput: EditText
    private lateinit var sendBtn: Button
    private lateinit var cancelBtn: Button
    private lateinit var progressBar: ProgressBar
    private lateinit var progressTitleTv: TextView
    private lateinit var progressDetailTv: TextView
    private lateinit var errorTv: TextView

    private val stateListener: (TransferState) -> Unit = { st ->
        runOnUiThread { renderTransferState(st) }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        buildUI()
        requestNotifPermIfNeeded()
        loadSavedEndpoint()
        handleIncomingIntent(intent)
        runDiscovery()
    }

    override fun onNewIntent(intent: Intent?) {
        super.onNewIntent(intent)
        if (intent != null) {
            setIntent(intent)
            handleIncomingIntent(intent)
            runDiscovery()
        }
    }

    override fun onStart() {
        super.onStart()
        TransferStateBus.addListener(stateListener)
    }

    override fun onStop() {
        super.onStop()
        TransferStateBus.removeListener(stateListener)
    }

    private fun requestNotifPermIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33) {
            if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), REQ_NOTIF_PERM)
            }
        }
    }

    private fun dp(v: Int): Int =
        TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v.toFloat(), resources.displayMetrics).toInt()

    private fun roundedBg(fillHex: String, strokeHex: String? = null, radiusDp: Int = 14): GradientDrawable {
        return GradientDrawable().apply {
            setColor(Color.parseColor(fillHex))
            cornerRadius = dp(radiusDp).toFloat()
            if (strokeHex != null) setStroke(dp(1), Color.parseColor(strokeHex))
        }
    }

    private fun makeCard(): LinearLayout {
        return LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            background = roundedBg("#12192E", "#253358", 14)
            setPadding(dp(16), dp(14), dp(16), dp(14))
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(14) }
        }
    }

    private fun makeButton(text: String, bgHex: String, textColor: Int = Color.WHITE): Button {
        return Button(this).apply {
            this.text = text
            isAllCaps = false
            setTextColor(textColor)
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
            typeface = Typeface.DEFAULT_BOLD
            background = roundedBg(bgHex, null, 10)
            setPadding(dp(14), dp(10), dp(14), dp(10))
        }
    }

    private fun buildUI() {
        val scroll = ScrollView(this).apply {
            setBackgroundColor(Color.parseColor("#0B1020"))
            isFillViewport = true
        }
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(16), dp(24), dp(16), dp(32))
        }
        scroll.addView(root)

        // Header
        root.addView(TextView(this).apply {
            text = "⚡ LanBeam"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 24f)
            typeface = Typeface.DEFAULT_BOLD
        })
        root.addView(TextView(this).apply {
            text = "IPv4-Only • Resumable 4MB Chunk • exFAT-Safe"
            setTextColor(Color.parseColor("#86EFAC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setPadding(0, dp(2), 0, dp(16))
        })

        // Card 1: Target PC
        val pcCard = makeCard()
        pcCard.addView(TextView(this).apply {
            text = "🖥️ เครื่อง PC ปลายทาง (IPv4)"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
            typeface = Typeface.DEFAULT_BOLD
        })
        peerStatusTv = TextView(this).apply {
            text = "กำลังค้นหา PC บน Wi-Fi..."
            setTextColor(Color.parseColor("#93C5FD"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            setPadding(0, dp(6), 0, dp(2))
        }
        pcCard.addView(peerStatusTv)

        peerDestTv = TextView(this).apply {
            text = ""
            setTextColor(Color.parseColor("#93A4C9"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setPadding(0, 0, 0, dp(10))
        }
        pcCard.addView(peerDestTv)

        val ipRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        ipInput = EditText(this).apply {
            hint = "IP เช่น 192.168.1.100"
            setTextColor(Color.WHITE)
            setHintTextColor(Color.parseColor("#64748B"))
            background = roundedBg("#0A0F1F", "#253358", 8)
            setPadding(dp(10), dp(8), dp(10), dp(8))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginEnd = dp(8)
            }
        }
        portInput = EditText(this).apply {
            hint = "8765"
            setText("8765")
            inputType = InputType.TYPE_CLASS_NUMBER
            setTextColor(Color.WHITE)
            setHintTextColor(Color.parseColor("#64748B"))
            background = roundedBg("#0A0F1F", "#253358", 8)
            setPadding(dp(10), dp(8), dp(10), dp(8))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
            layoutParams = LinearLayout.LayoutParams(dp(82), LinearLayout.LayoutParams.WRAP_CONTENT)
        }
        ipRow.addView(ipInput)
        ipRow.addView(portInput)
        pcCard.addView(ipRow)

        val pcBtnRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, dp(10), 0, 0)
        }
        val scanBtn = makeButton("🔍 ค้นหา PC", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginEnd = dp(8)
            }
            setOnClickListener { runDiscovery() }
        }
        val openWebBtn = makeButton("🌐 เปิดเว็บ PC", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
            setOnClickListener {
                val ip = ipInput.text.toString().trim()
                val port = portInput.text.toString().trim().toIntOrNull() ?: 8765
                if (ip.isNotBlank()) {
                    startActivity(Intent(Intent.ACTION_VIEW, Uri.parse("http://$ip:$port")))
                }
            }
        }
        pcBtnRow.addView(scanBtn)
        pcBtnRow.addView(openWebBtn)
        pcCard.addView(pcBtnRow)
        root.addView(pcCard)

        // Card 2: Selected Files & Action
        val fileCard = makeCard()
        fileCard.addView(TextView(this).apply {
            text = "📁 ไฟล์ที่จะส่ง"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
            typeface = Typeface.DEFAULT_BOLD
        })
        filesSummaryTv = TextView(this).apply {
            text = "ยังไม่ได้เลือกไฟล์ — แตะปุ่มด้านล่าง หรือกด Share จากแอป Files/Gallery"
            setTextColor(Color.parseColor("#93A4C9"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            setPadding(0, dp(8), 0, dp(12))
        }
        fileCard.addView(filesSummaryTv)

        val pickBtn = makeButton("➕ เลือกไฟล์ / วิดีโอ (เลือกหลายไฟล์ได้)", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(10) }
            setOnClickListener { openFilePicker() }
        }
        fileCard.addView(pickBtn)

        sendBtn = makeButton("⚡ ส่งเข้า PC ทันที", "#2563EB").apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            )
            setOnClickListener { startTransfer() }
        }
        fileCard.addView(sendBtn)
        root.addView(fileCard)

        // Card 3: Progress
        val progCard = makeCard()
        progressTitleTv = TextView(this).apply {
            text = "สถานะการส่ง"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
            typeface = Typeface.DEFAULT_BOLD
        }
        progCard.addView(progressTitleTv)

        progressBar = ProgressBar(this, null, android.R.attr.progressBarStyleHorizontal).apply {
            max = 100
            progress = 0
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                dp(12)
            ).apply {
                topMargin = dp(10)
                bottomMargin = dp(8)
            }
        }
        progCard.addView(progressBar)

        progressDetailTv = TextView(this).apply {
            text = "พร้อมส่งไฟล์"
            setTextColor(Color.parseColor("#93A4C9"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
        }
        progCard.addView(progressDetailTv)

        errorTv = TextView(this).apply {
            text = ""
            setTextColor(Color.parseColor("#FCA5A5"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            setPadding(0, dp(6), 0, 0)
            visibility = View.GONE
        }
        progCard.addView(errorTv)

        cancelBtn = makeButton("ยกเลิกการส่ง", "#7F1D1D").apply {
            visibility = View.GONE
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { topMargin = dp(10) }
            setOnClickListener {
                startService(Intent(this@MainActivity, TransferService::class.java).apply {
                    action = TransferService.ACTION_CANCEL
                })
            }
        }
        progCard.addView(cancelBtn)
        root.addView(progCard)

        setContentView(scroll)
    }

    private fun loadSavedEndpoint() {
        val prefs = getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
        val ip = prefs.getString(KEY_LAST_IP, "") ?: ""
        val port = prefs.getInt(KEY_LAST_PORT, 8765)
        if (ip.isNotBlank()) ipInput.setText(ip)
        portInput.setText(port.toString())
    }

    private fun saveEndpoint(ip: String, port: Int) {
        getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE).edit()
            .putString(KEY_LAST_IP, ip)
            .putInt(KEY_LAST_PORT, port)
            .apply()
    }

    private fun runDiscovery() {
        peerStatusTv.text = "กำลังค้นหา PC บน Wi-Fi (UDP IPv4)..."
        val savedIp = ipInput.text.toString().trim().ifBlank { null }
        val savedPort = portInput.text.toString().trim().toIntOrNull() ?: 8765

        Thread {
            val peers = LanDiscovery.discover(savedIp, savedPort)
            runOnUiThread {
                if (peers.isNotEmpty()) {
                    val p = peers.first()
                    selectedPeer = p
                    ipInput.setText(p.ip)
                    portInput.setText(p.port.toString())
                    saveEndpoint(p.ip, p.port)
                    peerStatusTv.text = "✓ พบ ${p.name} (${p.ip}:${p.port})"
                    peerStatusTv.setTextColor(Color.parseColor("#86EFAC"))
                    val freeGb = p.freeBytes.toDouble() / (1024.0 * 1024.0 * 1024.0)
                    peerDestTv.text = String.format("ปลายทาง: %s [%s • ว่าง %.1f GB]", p.destDir, p.fileSystem, freeGb)
                } else {
                    peerStatusTv.text = "ยังไม่พบ PC อัตโนมัติ — เปิด lanbeam.exe บน PC หรือกรอก IP เอง"
                    peerStatusTv.setTextColor(Color.parseColor("#FCD34D"))
                    peerDestTv.text = ""
                }
            }
        }.start()
    }

    private fun handleIncomingIntent(intent: Intent) {
        val action = intent.action ?: return
        val incoming = ArrayList<Uri>()
        when (action) {
            Intent.ACTION_SEND -> {
                @Suppress("DEPRECATION")
                val u = intent.getParcelableExtra<Uri>(Intent.EXTRA_STREAM)
                if (u != null) incoming.add(u)
            }
            Intent.ACTION_SEND_MULTIPLE -> {
                @Suppress("DEPRECATION")
                val list = intent.getParcelableArrayListExtra<Uri>(Intent.EXTRA_STREAM)
                if (list != null) incoming.addAll(list)
            }
        }
        if (incoming.isNotEmpty()) {
            selectedUris.clear()
            selectedUris.addAll(incoming)
            updateFilesSummary()
        }
    }

    private fun openFilePicker() {
        val i = Intent(Intent.ACTION_OPEN_DOCUMENT).apply {
            addCategory(Intent.CATEGORY_OPENABLE)
            type = "*/*"
            putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
        }
        @Suppress("DEPRECATION")
        startActivityForResult(i, REQ_PICK_FILES)
    }

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == REQ_PICK_FILES && resultCode == RESULT_OK && data != null) {
            selectedUris.clear()
            val clip = data.clipData
            if (clip != null) {
                for (i in 0 until clip.itemCount) {
                    selectedUris.add(clip.getItemAt(i).uri)
                }
            } else {
                data.data?.let { selectedUris.add(it) }
            }
            updateFilesSummary()
        }
    }

    private fun updateFilesSummary() {
        if (selectedUris.isEmpty()) {
            filesSummaryTv.text = "ยังไม่ได้เลือกไฟล์"
            return
        }
        var totalSize = 0L
        val names = ArrayList<String>()
        for (u in selectedUris) {
            try {
                contentResolver.query(u, arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE), null, null, null)?.use { c ->
                    if (c.moveToFirst()) {
                        val nIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                        val sIdx = c.getColumnIndex(OpenableColumns.SIZE)
                        if (nIdx >= 0 && !c.isNull(nIdx)) names.add(c.getString(nIdx))
                        if (sIdx >= 0 && !c.isNull(sIdx)) totalSize += c.getLong(sIdx)
                    }
                }
            } catch (_: Exception) {}
        }
        val sizeStr = if (totalSize >= 1024L * 1024 * 1024)
            String.format("%.2f GB", totalSize / (1024.0 * 1024.0 * 1024.0))
        else
            String.format("%.1f MB", totalSize / (1024.0 * 1024.0))

        val preview = names.take(3).joinToString("\n• ", prefix = "• ") +
            if (names.size > 3) "\n...และอีก ${names.size - 3} ไฟล์" else ""
        filesSummaryTv.text = "เลือกไว้ ${selectedUris.size} ไฟล์ (รวม $sizeStr)\n$preview"
        filesSummaryTv.setTextColor(Color.parseColor("#E8EEFC"))
    }

    private fun startTransfer() {
        val ip = ipInput.text.toString().trim()
        val port = portInput.text.toString().trim().toIntOrNull() ?: 8765
        if (ip.isBlank()) {
            errorTv.text = "กรุณากรอก IP ของ PC หรือกดค้นหา PC ก่อนครับ"
            errorTv.visibility = View.VISIBLE
            return
        }
        if (selectedUris.isEmpty()) {
            errorTv.text = "กรุณาเลือกไฟล์ก่อนส่งครับ"
            errorTv.visibility = View.VISIBLE
            return
        }
        errorTv.visibility = View.GONE
        saveEndpoint(ip, port)

        val svcIntent = Intent(this, TransferService::class.java).apply {
            action = TransferService.ACTION_START
            putExtra(TransferService.EXTRA_HOST, ip)
            putExtra(TransferService.EXTRA_PORT, port)
            putParcelableArrayListExtra(TransferService.EXTRA_URIS, ArrayList(selectedUris))
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            // Attach ClipData so Android grants URI read permissions to our ForegroundService
            val clip = android.content.ClipData.newRawUri("files", selectedUris[0])
            for (i in 1 until selectedUris.size) {
                clip.addItem(android.content.ClipData.Item(selectedUris[i]))
            }
            clipData = clip
        }
        startForegroundService(svcIntent)
    }

    private fun renderTransferState(st: TransferState) {
        val pct = if (st.fileTotalBytes > 0) ((st.fileBytesSent * 100L) / st.fileTotalBytes).toInt().coerceIn(0, 100)
        else if (st.doneAll) 100 else 0

        progressBar.progress = pct
        val resumeTag = if (st.resumed) " [Resumed]" else ""
        progressTitleTv.text = if (st.active) {
            "กำลังส่ง ${st.currentIndex}/${st.totalFiles}: ${st.currentFileName}$resumeTag"
        } else if (st.doneAll) {
            "✓ ส่งเสร็จสมบูรณ์"
        } else {
            "สถานะการส่ง"
        }
        progressDetailTv.text = st.statusText
        progressDetailTv.setTextColor(
            when {
                st.doneAll -> Color.parseColor("#86EFAC")
                st.errorText.isNotBlank() -> Color.parseColor("#FCA5A5")
                else -> Color.parseColor("#93C5FD")
            }
        )
        if (st.errorText.isNotBlank()) {
            errorTv.text = st.errorText
            errorTv.visibility = View.VISIBLE
        } else {
            errorTv.visibility = View.GONE
        }

        sendBtn.isEnabled = !st.active
        cancelBtn.visibility = if (st.active) View.VISIBLE else View.GONE
    }
}
