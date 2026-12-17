package com.lanbeam.app

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.DocumentsContract
import android.provider.MediaStore
import android.provider.OpenableColumns
import android.provider.Settings
import android.text.InputType
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.WindowInsets
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL
import java.util.ArrayDeque

class MainActivity : Activity() {
    companion object {
        private const val REQ_PICK_FILES = 101
        private const val REQ_NOTIF_PERM = 102
        private const val REQ_PICK_FOLDER = 103
        private const val REQ_MEDIASTORE_TRASH = 104
        private const val PREFS_NAME = "lanbeam_prefs"
        private const val KEY_LAST_IP = "last_ip"
        private const val KEY_LAST_PORT = "last_port"
    }

    private data class SelectedFilePreview(val uri: Uri, val name: String, val size: Long)
    private data class PcOutboxItem(
        val id: String,
        val name: String,
        val size: Long,
        val status: String,
        val filterBlocked: Boolean,
        val deleteAfterSend: Boolean
    )

    private val selectedUris = ArrayList<Uri>()
    private val selectedPreviews = ArrayList<SelectedFilePreview>()
    private var selectedTreeUri: Uri? = null
    private var scannedFolderTotalBytes: Long = 0L
    private var scannedFolderFileCount: Int = 0
    private var selectedPeer: PeerPC? = null
    private var previewScanThread: Thread? = null
    private var deleteFilter: DeleteFilter = DeleteFilter()
    private var lastTransferState: TransferState = TransferState()

    private lateinit var trashShortcutBtn: Button
    private lateinit var allFilesPermBtn: Button
    private lateinit var filesSummaryTv: TextView
    private lateinit var skipExistingCb: CheckBox
    private lateinit var deleteAfterSendCb: CheckBox
    private lateinit var filterBox: LinearLayout
    private lateinit var filterSummaryTv: TextView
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
    private lateinit var pendingTrashBtn: Button
    private lateinit var pendingPermBtn: Button
    private lateinit var pcOutboxContainer: LinearLayout
    private lateinit var pcOutboxHintTv: TextView

    private val stateListener: (TransferState) -> Unit = { st ->
        runOnUiThread { renderTransferState(st) }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        deleteFilter = DeleteFilter.load(this)
        buildUI()
        requestNotifPermIfNeeded()
        loadSavedEndpoint()
        handleIncomingIntent(intent)
        runDiscovery()
    }

    override fun onResume() {
        super.onResume()
        refreshTopShortcuts()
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

    private fun openAllFilesPermissionSettings() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            try {
                val i = Intent(Settings.ACTION_MANAGE_APP_ALL_FILES_ACCESS_PERMISSION).apply {
                    data = Uri.parse("package:$packageName")
                }
                startActivity(i)
            } catch (_: Exception) {
                startActivity(Intent(Settings.ACTION_MANAGE_ALL_FILES_ACCESS_PERMISSION))
            }
        }
    }

    private fun refreshTopShortcuts() {
        val hasAll = TrashManager.hasAllFilesAccess()
        if (hasAll) {
            val sum = TrashManager.getSummary(this)
            trashShortcutBtn.text = if (sum.count > 0) {
                "🗑️ ถังขยะ (${sum.count} • ${TrashManager.formatBytes(sum.usedBytes)})"
            } else {
                "🗑️ ถังขยะ (ว่าง)"
            }
            allFilesPermBtn.text = "✓ All Files พร้อม"
            allFilesPermBtn.background = roundedBg("#14532D", "#22C55E", 10)
        } else {
            trashShortcutBtn.text = "🗑️ ถังขยะ"
            allFilesPermBtn.text = "🔓 เปิดสิทธิ์ All Files"
            allFilesPermBtn.background = roundedBg("#78350F", "#F59E0B", 10)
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
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f)
            typeface = Typeface.DEFAULT_BOLD
            background = roundedBg(bgHex, null, 10)
            setPadding(dp(12), dp(9), dp(12), dp(9))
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

        scroll.setOnApplyWindowInsetsListener { _, insets ->
            val sys = insets.getInsets(WindowInsets.Type.systemBars())
            root.setPadding(dp(16), sys.top + dp(14), dp(16), sys.bottom + dp(28))
            insets
        }

        // Header
        root.addView(TextView(this).apply {
            text = "⚡ LanBeam"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 24f)
            typeface = Typeface.DEFAULT_BOLD
        })
        root.addView(TextView(this).apply {
            text = "IPv4-Only • SHA-256 Verified • Safe Move-to-Trash + Filter"
            setTextColor(Color.parseColor("#86EFAC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setPadding(0, dp(2), 0, dp(10))
        })

        // Top quick bar: Trash shortcut + All Files permission status
        val quickRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(14) }
        }
        trashShortcutBtn = makeButton("🗑️ ถังขยะ", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1.15f).apply {
                marginEnd = dp(8)
            }
            setOnClickListener { startActivity(Intent(this@MainActivity, TrashActivity::class.java)) }
        }
        allFilesPermBtn = makeButton("🔓 เปิดสิทธิ์ All Files", "#78350F").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
            setOnClickListener { openAllFilesPermissionSettings() }
        }
        quickRow.addView(trashShortcutBtn)
        quickRow.addView(allFilesPermBtn)
        root.addView(quickRow)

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

        // Card 2: Send to PC (with Safe Move-to-Trash & Filter)
        val fileCard = makeCard()
        fileCard.addView(TextView(this).apply {
            text = "📤 ส่งไฟล์ / โฟลเดอร์ไป PC"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
            typeface = Typeface.DEFAULT_BOLD
        })
        filesSummaryTv = TextView(this).apply {
            text = "เลือกได้ทั้งแบบทีละหลายไฟล์ หรือเลือกทั้งโฟลเดอร์ (รองรับเกิน 1,000+ ไฟล์)"
            setTextColor(Color.parseColor("#93A4C9"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            setPadding(0, dp(8), 0, dp(12))
        }
        fileCard.addView(filesSummaryTv)

        val pickFolderBtn = makeButton("📂 เลือกทั้งโฟลเดอร์ (ส่งทุกไฟล์ข้างใน)", "#0F766E").apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(8) }
            setOnClickListener { openFolderPicker() }
        }
        fileCard.addView(pickFolderBtn)

        val pickBtn = makeButton("➕ เลือกไฟล์ / วิดีโอ (หลายไฟล์)", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(10) }
            setOnClickListener { openFilePicker() }
        }
        fileCard.addView(pickBtn)

        skipExistingCb = CheckBox(this).apply {
            text = "ข้ามไฟล์ที่มีอยู่แล้วบน PC (ชื่อและขนาดเท่าเดิม — จะไม่ลบไฟล์ที่ข้าม)"
            isChecked = true
            setTextColor(Color.parseColor("#CBD5E1"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f)
            setPadding(dp(4), 0, 0, dp(6))
        }
        fileCard.addView(skipExistingCb)

        deleteAfterSendCb = CheckBox(this).apply {
            text = "🗑️ ส่งเสร็จแล้วย้ายต้นทางลงถังขยะ (ตรวจ SHA-256 100%)"
            isChecked = false
            setTextColor(Color.parseColor("#FDE68A"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            typeface = Typeface.DEFAULT_BOLD
            setPadding(dp(4), 0, 0, dp(8))
            setOnCheckedChangeListener { _, isChecked ->
                filterBox.visibility = if (isChecked) View.VISIBLE else View.GONE
            }
        }
        fileCard.addView(deleteAfterSendCb)

        // Filter settings box (visible when Move-to-Trash is enabled)
        filterBox = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            visibility = View.GONE
            background = roundedBg("#0A0F1F", "#334155", 10)
            setPadding(dp(12), dp(10), dp(12), dp(10))
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(10) }
        }
        filterSummaryTv = TextView(this).apply {
            text = "🛡️ ฟิลเตอร์ไม่ลบ: ${deleteFilter.summaryText()}"
            setTextColor(Color.parseColor("#93C5FD"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setPadding(0, 0, 0, dp(8))
        }
        filterBox.addView(filterSummaryTv)

        val filterBtnRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        val editFilterBtn = makeButton("🎛️ ตั้งค่าฟิลเตอร์", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginEnd = dp(8)
            }
            setOnClickListener { showFilterDialog() }
        }
        val excludeFilesBtn = makeButton("📋 ยกเว้นรายไฟล์", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
            setOnClickListener { showExcludeFilesDialog() }
        }
        filterBtnRow.addView(editFilterBtn)
        filterBtnRow.addView(excludeFilesBtn)
        filterBox.addView(filterBtnRow)
        fileCard.addView(filterBox)

        sendBtn = makeButton("⚡ ส่งเข้า PC ทันที", "#2563EB").apply {
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            )
            setOnClickListener { startTransfer() }
        }
        fileCard.addView(sendBtn)
        root.addView(fileCard)

        // Card 3: Progress & Post-transfer Pending Actions
        val progCard = makeCard()
        progressTitleTv = TextView(this).apply {
            text = "สถานะการรับ-ส่ง"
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

        pendingTrashBtn = makeButton("🗑️ ย้ายไฟล์ลงถังขยะระบบ", "#0F766E").apply {
            visibility = View.GONE
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { topMargin = dp(10) }
            setOnClickListener { triggerMediaStoreTrashRequest() }
        }
        progCard.addView(pendingTrashBtn)

        pendingPermBtn = makeButton("⚠️ จัดการไฟล์ที่ลงถังขยะไม่ได้", "#9A3412").apply {
            visibility = View.GONE
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { topMargin = dp(8) }
            setOnClickListener { showPendingPermanentDialog() }
        }
        progCard.addView(pendingPermBtn)

        cancelBtn = makeButton("ยกเลิก", "#7F1D1D").apply {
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

        // Card 4: Receive files from PC (PC Outbox -> Phone, with SHA-256 verify + PC Recycle Bin)
        val rxCard = makeCard()
        val rxHeader = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        rxHeader.addView(TextView(this).apply {
            text = "📥 รับไฟล์จาก PC (Outbox)"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
            typeface = Typeface.DEFAULT_BOLD
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
        })
        rxHeader.addView(makeButton("🔄 โหลดรายการ", "#1E293B").apply {
            setOnClickListener { fetchPcOutbox() }
        })
        rxCard.addView(rxHeader)

        pcOutboxHintTv = TextView(this).apply {
            text = "เพิ่มไฟล์ที่แท็บ \"ส่งไปมือถือ\" บน PC แล้วกดโหลดรายการเพื่อรับเข้า Download/LanBeam (ตรวจ SHA-256 อัตโนมัติ)"
            setTextColor(Color.parseColor("#93A4C9"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setPadding(0, dp(6), 0, dp(8))
        }
        rxCard.addView(pcOutboxHintTv)

        pcOutboxContainer = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        rxCard.addView(pcOutboxContainer)
        root.addView(rxCard)

        setContentView(scroll)
    }

    private fun showFilterDialog() {
        val box = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(18), dp(12), dp(18), dp(6))
        }
        fun addField(label: String, initial: String, hint: String, numeric: Boolean = false): EditText {
            box.addView(TextView(this).apply {
                text = label
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f)
                setPadding(0, dp(6), 0, dp(2))
            })
            val et = EditText(this).apply {
                setText(initial)
                this.hint = hint
                if (numeric) inputType = InputType.TYPE_CLASS_NUMBER
            }
            box.addView(et)
            return et
        }
        val exExt = addField("ยกเว้นนามสกุล (ไม่ลบ):", deleteFilter.excludeExtensions.joinToString(", "), "เช่น jpg, png, pdf")
        val incExt = addField("ลบเฉพาะนามสกุล (เว้นว่าง = ทั้งหมด):", deleteFilter.includeExtensions.joinToString(", "), "เช่น mp4, mov, mkv")
        val exKw = addField("ยกเว้นชื่อไฟล์/โฟลเดอร์ที่มีคำว่า:", deleteFilter.excludeKeywords.joinToString(", "), "เช่น keep, final, edit")
        val minMb = addField("ลบเฉพาะไฟล์ขนาดใหญ่กว่า (MB):", deleteFilter.minSizeMb.toString(), "0 = ไม่จำกัด", numeric = true)

        AlertDialog.Builder(this)
            .setTitle("🎛️ ตั้งค่าฟิลเตอร์ไม่ลบไฟล์")
            .setView(box)
            .setPositiveButton("บันทึก") { _, _ ->
                deleteFilter = deleteFilter.copy(
                    excludeExtensions = DeleteFilter.parseCsv(exExt.text.toString(), stripDot = true),
                    includeExtensions = DeleteFilter.parseCsv(incExt.text.toString(), stripDot = true),
                    excludeKeywords = DeleteFilter.parseCsv(exKw.text.toString(), stripDot = false),
                    minSizeMb = minMb.text.toString().trim().toLongOrNull()?.coerceAtLeast(0L) ?: 0L
                )
                DeleteFilter.save(this, deleteFilter)
                filterSummaryTv.text = "🛡️ ฟิลเตอร์ไม่ลบ: ${deleteFilter.summaryText()}"
            }
            .setNeutralButton("ล้างฟิลเตอร์") { _, _ ->
                deleteFilter = DeleteFilter()
                DeleteFilter.save(this, deleteFilter)
                filterSummaryTv.text = "🛡️ ฟิลเตอร์ไม่ลบ: ${deleteFilter.summaryText()}"
            }
            .setNegativeButton("ยกเลิก", null)
            .show()
    }

    private fun showExcludeFilesDialog() {
        if (selectedPreviews.isEmpty()) {
            Toast.makeText(
                this,
                if (selectedTreeUri != null) "โหมดทั้งโฟลเดอร์ใช้ฟิลเตอร์นามสกุล/คำ/ขนาดด้านซ้ายได้เลยครับ" else "กรุณาเลือกไฟล์ก่อนครับ",
                Toast.LENGTH_LONG
            ).show()
            return
        }
        val labels = selectedPreviews.map { "${it.name} (${formatSize(it.size)})" }.toTypedArray()
        val checked = BooleanArray(selectedPreviews.size) { idx ->
            selectedPreviews[idx].uri.toString() in deleteFilter.excludedUris
        }
        AlertDialog.Builder(this)
            .setTitle("🛡️ ติ๊กไฟล์ที่ต้องการเก็บไว้ (ไม่ลบ)")
            .setMultiChoiceItems(labels, checked) { _, which, isChecked ->
                checked[which] = isChecked
            }
            .setPositiveButton("บันทึก") { _, _ ->
                val newSet = LinkedHashSet<String>()
                for (i in selectedPreviews.indices) {
                    if (checked[i]) newSet.add(selectedPreviews[i].uri.toString())
                }
                deleteFilter = deleteFilter.copy(excludedUris = newSet)
                DeleteFilter.save(this, deleteFilter)
                filterSummaryTv.text = "🛡️ ฟิลเตอร์ไม่ลบ: ${deleteFilter.summaryText()}"
            }
            .setNegativeButton("ยกเลิก", null)
            .show()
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
                    fetchPcOutbox()
                } else {
                    peerStatusTv.text = "ยังไม่พบ PC อัตโนมัติ — เปิด lanbeam.exe บน PC หรือกรอก IP เอง"
                    peerStatusTv.setTextColor(Color.parseColor("#FCD34D"))
                    peerDestTv.text = ""
                }
            }
        }.start()
    }

    private fun fetchPcOutbox() {
        val ip = ipInput.text.toString().trim()
        val port = portInput.text.toString().trim().toIntOrNull() ?: 8765
        if (ip.isBlank()) return
        pcOutboxHintTv.text = "กำลังดึงรายการจาก PC..."
        Thread {
            try {
                val conn = (URL("http://$ip:$port/api/outbox").openConnection() as HttpURLConnection).apply {
                    requestMethod = "GET"
                    connectTimeout = 4000
                    readTimeout = 4000
                }
                val text = try {
                    if (conn.responseCode != 200) throw Exception("HTTP ${conn.responseCode}")
                    conn.inputStream.bufferedReader(Charsets.UTF_8).readText()
                } finally {
                    conn.disconnect()
                }
                val obj = JSONObject(text)
                val delAfter = obj.optJSONObject("settings")?.optBoolean("deleteAfterSend", false) ?: false
                val arr = obj.optJSONArray("items")
                val list = ArrayList<PcOutboxItem>()
                if (arr != null) {
                    for (i in 0 until arr.length()) {
                        val it = arr.optJSONObject(i) ?: continue
                        val st = it.optString("status", "ready")
                        if (st == "trashed" || st == "deleted_permanently") continue
                        list.add(
                            PcOutboxItem(
                                id = it.optString("id"),
                                name = it.optString("name"),
                                size = it.optLong("size", 0L),
                                status = st,
                                filterBlocked = it.optBoolean("filterBlocked", false),
                                deleteAfterSend = delAfter
                            )
                        )
                    }
                }
                runOnUiThread { renderPcOutbox(ip, port, list, delAfter) }
            } catch (e: Exception) {
                runOnUiThread {
                    pcOutboxHintTv.text = "โหลดรายการจาก PC ไม่ได้: ${e.message}"
                    pcOutboxContainer.removeAllViews()
                }
            }
        }.start()
    }

    private fun renderPcOutbox(ip: String, port: Int, list: List<PcOutboxItem>, delAfter: Boolean) {
        pcOutboxContainer.removeAllViews()
        if (list.isEmpty()) {
            pcOutboxHintTv.text = "ยังไม่มีไฟล์ในกล่องส่งออกบน PC — เพิ่มไฟล์ในแท็บ \"ส่งไปมือถือ\" บน PC แล้วกดรีเฟรช"
            return
        }
        pcOutboxHintTv.text = if (delAfter) {
            "พบ ${list.size} ไฟล์ • โหมด PC: ส่งเสร็จแล้วจะย้ายต้นทางลงถังขยะ Windows (ตรวจ SHA-256)"
        } else {
            "พบ ${list.size} ไฟล์พร้อมรับเข้า Download/LanBeam"
        }

        for (item in list) {
            val row = LinearLayout(this).apply {
                orientation = LinearLayout.HORIZONTAL
                gravity = Gravity.CENTER_VERTICAL
                background = roundedBg("#0A0F1F", "#253358", 10)
                setPadding(dp(10), dp(8), dp(10), dp(8))
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply { bottomMargin = dp(8) }
            }
            val info = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                    marginEnd = dp(8)
                }
            }
            info.addView(TextView(this).apply {
                text = "📄 ${item.name}"
                setTextColor(Color.parseColor("#E8EEFC"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
                typeface = Typeface.DEFAULT_BOLD
            })
            val tag = when {
                item.deleteAfterSend && item.filterBlocked -> " • 🛡️ PC เก็บไว้ตามฟิลเตอร์"
                item.deleteAfterSend -> " • 🗑️ PC จะย้ายลงถังขยะหลังส่ง"
                else -> ""
            }
            info.addView(TextView(this).apply {
                text = "${formatSize(item.size)}$tag"
                setTextColor(Color.parseColor("#93A4C9"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f)
            })
            val dlBtn = makeButton("⬇️ รับ", "#2563EB").apply {
                setOnClickListener {
                    val svc = Intent(this@MainActivity, TransferService::class.java).apply {
                        action = TransferService.ACTION_DOWNLOAD_OUTBOX
                        putExtra(TransferService.EXTRA_HOST, ip)
                        putExtra(TransferService.EXTRA_PORT, port)
                        putExtra(TransferService.EXTRA_OUTBOX_ID, item.id)
                        putExtra(TransferService.EXTRA_OUTBOX_NAME, item.name)
                        putExtra(TransferService.EXTRA_OUTBOX_SIZE, item.size)
                    }
                    startForegroundService(svc)
                }
            }
            row.addView(info)
            row.addView(dlBtn)
            pcOutboxContainer.addView(row)
        }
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
            selectedTreeUri = null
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
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
        }
        @Suppress("DEPRECATION")
        startActivityForResult(i, REQ_PICK_FILES)
    }

    private fun openFolderPicker() {
        val i = Intent(Intent.ACTION_OPEN_DOCUMENT_TREE).apply {
            addFlags(
                Intent.FLAG_GRANT_READ_URI_PERMISSION or
                    Intent.FLAG_GRANT_WRITE_URI_PERMISSION or
                    Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION
            )
        }
        @Suppress("DEPRECATION")
        startActivityForResult(i, REQ_PICK_FOLDER)
    }

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == REQ_MEDIASTORE_TRASH) {
            if (resultCode == RESULT_OK) {
                Toast.makeText(this, "ย้ายไฟล์ลงถังขยะระบบแล้ว ✓", Toast.LENGTH_SHORT).show()
                pendingTrashBtn.visibility = View.GONE
            }
            return
        }
        if (resultCode != RESULT_OK || data == null) return

        if (requestCode == REQ_PICK_FILES) {
            selectedTreeUri = null
            scannedFolderTotalBytes = 0L
            scannedFolderFileCount = 0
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
        } else if (requestCode == REQ_PICK_FOLDER) {
            val tree = data.data ?: return
            try {
                contentResolver.takePersistableUriPermission(
                    tree,
                    Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION
                )
            } catch (_: Exception) {
                try {
                    contentResolver.takePersistableUriPermission(tree, Intent.FLAG_GRANT_READ_URI_PERMISSION)
                } catch (_: Exception) {}
            }
            selectedUris.clear()
            selectedPreviews.clear()
            selectedTreeUri = tree
            previewSelectedFolder(tree)
        }
    }

    private fun previewSelectedFolder(treeUri: Uri) {
        val docId = DocumentsContract.getTreeDocumentId(treeUri)
        val folderName = docId.substringAfterLast('/').substringAfterLast(':').ifBlank { "Folder" }
        filesSummaryTv.text = "📂 โฟลเดอร์: $folderName\nกำลังนับจำนวนไฟล์และขนาดรวม..."
        filesSummaryTv.setTextColor(Color.parseColor("#93C5FD"))
        scannedFolderTotalBytes = 0L
        scannedFolderFileCount = 0

        previewScanThread?.interrupt()
        previewScanThread = Thread {
            var count = 0
            var totalBytes = 0L
            var subFolders = 0
            val queue = ArrayDeque<String>()
            queue.add(docId)
            val proj = arrayOf(
                DocumentsContract.Document.COLUMN_DOCUMENT_ID,
                DocumentsContract.Document.COLUMN_MIME_TYPE,
                DocumentsContract.Document.COLUMN_SIZE
            )
            var lastUi = 0L
            while (queue.isNotEmpty() && !Thread.currentThread().isInterrupted) {
                val cur = queue.removeFirst()
                val childUri = DocumentsContract.buildChildDocumentsUriUsingTree(treeUri, cur)
                try {
                    contentResolver.query(childUri, proj, null, null, null)?.use { c ->
                        while (c.moveToNext() && !Thread.currentThread().isInterrupted) {
                            val cid = c.getString(0) ?: continue
                            val mime = if (!c.isNull(1)) c.getString(1) else ""
                            if (mime == DocumentsContract.Document.MIME_TYPE_DIR) {
                                subFolders++
                                queue.add(cid)
                            } else {
                                count++
                                if (!c.isNull(2)) totalBytes += c.getLong(2).coerceAtLeast(0L)
                                val now = System.currentTimeMillis()
                                if (now - lastUi > 250) {
                                    lastUi = now
                                    val cSnap = count
                                    val bSnap = totalBytes
                                    runOnUiThread {
                                        if (selectedTreeUri == treeUri) {
                                            filesSummaryTv.text = "📂 โฟลเดอร์: $folderName\nกำลังสแกน... พบแล้ว $cSnap ไฟล์ (${formatSize(bSnap)})"
                                        }
                                    }
                                }
                            }
                        }
                    }
                } catch (_: Exception) {}
            }
            if (!Thread.currentThread().isInterrupted) {
                scannedFolderFileCount = count
                scannedFolderTotalBytes = totalBytes
                runOnUiThread {
                    if (selectedTreeUri == treeUri) {
                        val subTxt = if (subFolders > 0) " (รวม $subFolders โฟลเดอร์ย่อย)" else ""
                        filesSummaryTv.text = "📂 โฟลเดอร์: $folderName$subTxt\nพบทั้งหมด $count ไฟล์ • รวม ${formatSize(totalBytes)}"
                        filesSummaryTv.setTextColor(Color.parseColor("#E8EEFC"))
                    }
                }
            }
        }.apply { start() }
    }

    private fun formatSize(totalSize: Long): String {
        return if (totalSize >= 1024L * 1024 * 1024)
            String.format("%.2f GB", totalSize / (1024.0 * 1024.0 * 1024.0))
        else
            String.format("%.1f MB", totalSize / (1024.0 * 1024.0))
    }

    private fun updateFilesSummary() {
        selectedPreviews.clear()
        if (selectedUris.isEmpty()) {
            filesSummaryTv.text = "ยังไม่ได้เลือกไฟล์"
            return
        }
        var totalSize = 0L
        for (u in selectedUris) {
            var n = "file"
            var s = 0L
            try {
                contentResolver.query(u, arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE), null, null, null)?.use { c ->
                    if (c.moveToFirst()) {
                        val nIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                        val sIdx = c.getColumnIndex(OpenableColumns.SIZE)
                        if (nIdx >= 0 && !c.isNull(nIdx)) n = c.getString(nIdx)
                        if (sIdx >= 0 && !c.isNull(sIdx)) s = c.getLong(sIdx)
                    }
                }
            } catch (_: Exception) {}
            totalSize += s
            selectedPreviews.add(SelectedFilePreview(u, n, s))
        }
        val preview = selectedPreviews.take(3).joinToString("\n• ", prefix = "• ") { it.name } +
            if (selectedPreviews.size > 3) "\n...และอีก ${selectedPreviews.size - 3} ไฟล์" else ""
        filesSummaryTv.text = "เลือกไว้ ${selectedUris.size} ไฟล์ (รวม ${formatSize(totalSize)})\n$preview"
        filesSummaryTv.setTextColor(Color.parseColor("#E8EEFC"))
    }

    private fun estimateDeletableBytes(): Long {
        if (selectedTreeUri != null) return scannedFolderTotalBytes
        var sum = 0L
        for (p in selectedPreviews) {
            if (deleteFilter.evaluate(p.name, "", p.size, p.uri.toString()).allowDelete) {
                sum += p.size
            }
        }
        return sum
    }

    private fun startTransfer() {
        val ip = ipInput.text.toString().trim()
        val port = portInput.text.toString().trim().toIntOrNull() ?: 8765
        if (ip.isBlank()) {
            errorTv.text = "กรุณากรอก IP ของ PC หรือกดค้นหา PC ก่อนครับ"
            errorTv.visibility = View.VISIBLE
            return
        }
        val tree = selectedTreeUri
        if (tree == null && selectedUris.isEmpty()) {
            errorTv.text = "กรุณาเลือกโฟลเดอร์หรือไฟล์ก่อนส่งครับ"
            errorTv.visibility = View.VISIBLE
            return
        }
        errorTv.visibility = View.GONE
        saveEndpoint(ip, port)

        val deleteAfter = deleteAfterSendCb.isChecked
        if (!deleteAfter) {
            launchUploadService(ip, port, tree, deleteAfterSend = false, allowPermanentFallback = false)
            return
        }

        // Pre-flight check: All Files Access & Trash quota!
        val hasAll = TrashManager.hasAllFilesAccess()
        val trashSum = TrashManager.getSummary(this)
        val estBytes = estimateDeletableBytes()

        if (!hasAll) {
            AlertDialog.Builder(this)
                .setTitle("🔓 แนะนำให้เปิดสิทธิ์ All Files Access ก่อน")
                .setMessage(
                    "ตอนนี้ยังไม่ได้เปิดสิทธิ์ All Files Access ทำให้ไม่สามารถใช้ถังขยะ LanBeam (กู้คืนได้) สำหรับทุกไฟล์\n\n" +
                        "• แตะ \"เปิดสิทธิ์\" เพื่อใช้งานถังขยะ LanBeam\n" +
                        "• หรือเลือก \"ยอมรับความเสี่ยง\" เพื่อให้ลบถาวรทันทีสำหรับไฟล์ที่ลงถังขยะระบบไม่ได้"
                )
                .setPositiveButton("🔓 เปิดสิทธิ์ All Files") { _, _ -> openAllFilesPermissionSettings() }
                .setNeutralButton("ส่งต่อ (เก็บไฟล์ที่ลงถังขยะไม่ได้ไว้)") { _, _ ->
                    launchUploadService(ip, port, tree, deleteAfterSend = true, allowPermanentFallback = false)
                }
                .setNegativeButton("⚠️ ยอมรับความเสี่ยง ลบถาวร") { _, _ ->
                    launchUploadService(ip, port, tree, deleteAfterSend = true, allowPermanentFallback = true)
                }
                .show()
            return
        }

        if (estBytes > trashSum.remainingQuotaBytes) {
            AlertDialog.Builder(this)
                .setTitle("⚠️ ถังขยะ LanBeam ไม่พอรองรับไฟล์ทั้งหมด")
                .setMessage(
                    "ขนาดไฟล์ที่จะย้ายลงถังขยะ: ~${formatSize(estBytes)}\n" +
                        "พื้นที่ถังขยะคงเหลือ: ${formatSize(trashSum.remainingQuotaBytes)} (โควต้า ${formatSize(trashSum.quotaBytes)})\n\n" +
                        "ไฟล์ที่ลงถังขยะไม่ได้จะไม่สามารถย้ายเข้าถังขยะได้ คุณต้องการยอมรับความเสี่ยงให้ \"ลบถาวร\" เฉพาะไฟล์ที่ลงถังขยะไม่ได้หลังส่งและตรวจ SHA-256 ผ่าน 100% หรือไม่?"
                )
                .setPositiveButton("🛡️ เก็บส่วนที่เกินไว้ไม่ลบ") { _, _ ->
                    launchUploadService(ip, port, tree, deleteAfterSend = true, allowPermanentFallback = false)
                }
                .setNeutralButton("🗑️ เปิดถังขยะไปล้างก่อน") { _, _ ->
                    startActivity(Intent(this, TrashActivity::class.java))
                }
                .setNegativeButton("🔥 ยอมรับความเสี่ยง ลบถาวร") { _, _ ->
                    launchUploadService(ip, port, tree, deleteAfterSend = true, allowPermanentFallback = true)
                }
                .show()
            return
        }

        launchUploadService(ip, port, tree, deleteAfterSend = true, allowPermanentFallback = false)
    }

    private fun launchUploadService(
        ip: String,
        port: Int,
        tree: Uri?,
        deleteAfterSend: Boolean,
        allowPermanentFallback: Boolean
    ) {
        val svcIntent = Intent(this, TransferService::class.java).apply {
            action = TransferService.ACTION_START
            putExtra(TransferService.EXTRA_HOST, ip)
            putExtra(TransferService.EXTRA_PORT, port)
            putExtra(TransferService.EXTRA_SKIP_EXISTING, skipExistingCb.isChecked)
            putExtra(TransferService.EXTRA_DELETE_AFTER_SEND, deleteAfterSend)
            putExtra(TransferService.EXTRA_ALLOW_PERMANENT_FALLBACK, allowPermanentFallback)
            putExtra(TransferService.EXTRA_FILTER_JSON, deleteFilter.toJsonString())
            addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
            if (tree != null) {
                putExtra(TransferService.EXTRA_TREE_URI, tree)
                clipData = android.content.ClipData.newRawUri("folder", tree)
            } else {
                putParcelableArrayListExtra(TransferService.EXTRA_URIS, ArrayList(selectedUris))
                val clip = android.content.ClipData.newRawUri("files", selectedUris[0])
                for (i in 1 until selectedUris.size) {
                    clip.addItem(android.content.ClipData.Item(selectedUris[i]))
                }
                clipData = clip
            }
        }
        startForegroundService(svcIntent)
    }

    private fun triggerMediaStoreTrashRequest() {
        val uris = lastTransferState.pendingMediaStoreTrashUris
        if (uris.isEmpty()) return
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            try {
                val pi = MediaStore.createTrashRequest(contentResolver, uris, true)
                @Suppress("DEPRECATION")
                startIntentSenderForResult(pi.intentSender, REQ_MEDIASTORE_TRASH, null, 0, 0, 0)
            } catch (e: Exception) {
                Toast.makeText(this, "เรียกถังขยะระบบไม่ได้: ${e.message}", Toast.LENGTH_LONG).show()
            }
        }
    }

    private fun showPendingPermanentDialog() {
        val items = lastTransferState.pendingPermanentItems
        if (items.isEmpty()) return
        val totalSz = items.sumOf { it.size }
        AlertDialog.Builder(this)
            .setTitle("⚠️ มี ${items.size} ไฟล์ที่ลงถังขยะไม่ได้ (${formatSize(totalSz)})")
            .setMessage(
                "ไฟล์เหล่านี้ส่งเข้า PC และตรวจ SHA-256 ผ่าน 100% แล้ว แต่ลงถังขยะไม่ได้เพราะถังขยะเต็มหรือไม่รองรับ\n\n" +
                    "คุณต้องการยอมรับความเสี่ยงเพื่อ \"ลบถาวร\" ทั้ง ${items.size} ไฟล์นี้หรือไม่?"
            )
            .setPositiveButton("🔥 ยอมรับความเสี่ยง ลบถาวร ${items.size} ไฟล์") { _, _ ->
                var okCnt = 0
                for (it in items) {
                    val r = TrashManager.trashOrDeleteSource(
                        this, it.uri, it.displayName, it.size, it.sha256,
                        allowPermanentFallback = true
                    )
                    if (r.outcome == TrashOutcome.DELETED_PERMANENTLY || r.outcome == TrashOutcome.TRASHED) okCnt++
                }
                Toast.makeText(this, "จัดการลบแล้ว $okCnt/${items.size} ไฟล์", Toast.LENGTH_LONG).show()
                pendingPermBtn.visibility = View.GONE
                refreshTopShortcuts()
            }
            .setNeutralButton("🗑️ เปิดถังขยะไปล้าง") { _, _ ->
                startActivity(Intent(this, TrashActivity::class.java))
            }
            .setNegativeButton("เก็บไฟล์ไว้", null)
            .show()
    }

    private fun renderTransferState(st: TransferState) {
        lastTransferState = st
        val pct = if (st.scanning) {
            0
        } else if (st.totalFiles > 1 && st.active) {
            val curFilePct = if (st.fileTotalBytes > 0) ((st.fileBytesSent * 100L) / st.fileTotalBytes) else 0L
            (((st.currentIndex - 1).coerceAtLeast(0) * 100L + curFilePct) / st.totalFiles).toInt().coerceIn(0, 100)
        } else if (st.fileTotalBytes > 0) {
            ((st.fileBytesSent * 100L) / st.fileTotalBytes).toInt().coerceIn(0, 100)
        } else if (st.doneAll) {
            100
        } else {
            0
        }

        progressBar.isIndeterminate = st.scanning
        progressBar.progress = pct
        val resumeTag = if (st.resumed) " [Resumed]" else ""
        progressTitleTv.text = when {
            st.scanning -> "กำลังสแกนโฟลเดอร์..."
            st.active -> "กำลังทำงาน ${st.currentIndex}/${st.totalFiles}: ${st.currentFileName}$resumeTag"
            st.doneAll -> "✓ เสร็จสมบูรณ์"
            else -> "สถานะการรับ-ส่ง"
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

        if (!st.active && st.pendingMediaStoreTrashUris.isNotEmpty()) {
            pendingTrashBtn.text = "🗑️ ย้าย ${st.pendingMediaStoreTrashUris.size} ไฟล์ลงถังขยะระบบ"
            pendingTrashBtn.visibility = View.VISIBLE
        } else {
            pendingTrashBtn.visibility = View.GONE
        }

        if (!st.active && st.pendingPermanentItems.isNotEmpty()) {
            pendingPermBtn.text = "⚠️ จัดการ ${st.pendingPermanentItems.size} ไฟล์ที่ลงถังขยะไม่ได้ (ยอมรับความเสี่ยง/ล้างถังขยะ)"
            pendingPermBtn.visibility = View.VISIBLE
        } else {
            pendingPermBtn.visibility = View.GONE
        }

        if (st.doneAll) {
            refreshTopShortcuts()
            fetchPcOutbox()
        }
    }
}
