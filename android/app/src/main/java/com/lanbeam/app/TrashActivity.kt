package com.lanbeam.app

import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import android.util.TypedValue
import android.view.Gravity
import android.view.WindowInsets
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class TrashActivity : Activity() {
    private lateinit var summaryTv: TextView
    private lateinit var quotaBar: ProgressBar
    private lateinit var listContainer: LinearLayout

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        buildUI()
    }

    override fun onResume() {
        super.onResume()
        refreshTrashList()
    }

    private fun dp(v: Int): Int =
        TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v.toFloat(), resources.displayMetrics).toInt()

    private fun roundedBg(fillHex: String, strokeHex: String? = null, radiusDp: Int = 12): GradientDrawable {
        return GradientDrawable().apply {
            setColor(Color.parseColor(fillHex))
            cornerRadius = dp(radiusDp).toFloat()
            if (strokeHex != null) setStroke(dp(1), Color.parseColor(strokeHex))
        }
    }

    private fun makeBtn(label: String, bgHex: String): Button {
        return Button(this).apply {
            text = label
            isAllCaps = false
            setTextColor(Color.WHITE)
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            typeface = Typeface.DEFAULT_BOLD
            background = roundedBg(bgHex, null, 9)
            setPadding(dp(12), dp(8), dp(12), dp(8))
        }
    }

    private fun buildUI() {
        val scroll = ScrollView(this).apply {
            setBackgroundColor(Color.parseColor("#0B1020"))
            isFillViewport = true
        }
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(16), dp(20), dp(16), dp(32))
        }
        scroll.addView(root)
        scroll.setOnApplyWindowInsetsListener { _, insets ->
            val sys = insets.getInsets(WindowInsets.Type.systemBars())
            root.setPadding(dp(16), sys.top + dp(12), dp(16), sys.bottom + dp(28))
            insets
        }

        val topRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(12) }
        }
        val backBtn = makeBtn("← กลับ", "#1E293B").apply {
            setOnClickListener { finish() }
        }
        val titleTv = TextView(this).apply {
            text = "  🗑️ ถังขยะ LanBeam"
            setTextColor(Color.parseColor("#E8EEFC"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 20f)
            typeface = Typeface.DEFAULT_BOLD
        }
        topRow.addView(backBtn)
        topRow.addView(titleTv)
        root.addView(topRow)

        // Quota & Action card
        val card = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            background = roundedBg("#12192E", "#253358", 14)
            setPadding(dp(14), dp(12), dp(14), dp(12))
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(14) }
        }
        summaryTv = TextView(this).apply {
            text = "กำลังโหลด..."
            setTextColor(Color.parseColor("#CBD5E1"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
        }
        card.addView(summaryTv)

        quotaBar = ProgressBar(this, null, android.R.attr.progressBarStyleHorizontal).apply {
            max = 100
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                dp(10)
            ).apply {
                topMargin = dp(8)
                bottomMargin = dp(10)
            }
        }
        card.addView(quotaBar)

        val btnRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
        }
        val quotaBtn = makeBtn("⚙️ ตั้งโควต้าถังขยะ", "#1E293B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                marginEnd = dp(8)
            }
            setOnClickListener { showQuotaDialog() }
        }
        val emptyBtn = makeBtn("🔥 ล้างถังขยะทั้งหมด", "#991B1B").apply {
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
            setOnClickListener { confirmEmptyTrash() }
        }
        btnRow.addView(quotaBtn)
        btnRow.addView(emptyBtn)
        card.addView(btnRow)

        val hintTv = TextView(this).apply {
            text = "โฟลเดอร์: /storage/emulated/0/LanBeam_Trash (ซ่อนจาก Gallery ด้วย .nomedia)"
            setTextColor(Color.parseColor("#64748B"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f)
            setPadding(0, dp(8), 0, 0)
        }
        card.addView(hintTv)
        root.addView(card)

        listContainer = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
        }
        root.addView(listContainer)

        setContentView(scroll)
    }

    private fun showQuotaDialog() {
        val options = arrayOf("2 GB", "5 GB", "10 GB (แนะนำ)", "20 GB", "50 GB", "100 GB")
        val values = longArrayOf(2L, 5L, 10L, 20L, 50L, 100L)
        AlertDialog.Builder(this)
            .setTitle("กำหนดขนาดสูงสุดของถังขยะ LanBeam")
            .setItems(options) { _, which ->
                TrashManager.setQuotaGb(this, values[which])
                refreshTrashList()
            }
            .setNegativeButton("ยกเลิก", null)
            .show()
    }

    private fun confirmEmptyTrash() {
        val sum = TrashManager.getSummary(this)
        if (sum.count == 0) {
            Toast.makeText(this, "ถังขยะว่างอยู่แล้ว", Toast.LENGTH_SHORT).show()
            return
        }
        AlertDialog.Builder(this)
            .setTitle("ล้างถังขยะทั้งหมด?")
            .setMessage("ต้องการลบถาวร ${sum.count} ไฟล์ (${TrashManager.formatBytes(sum.usedBytes)}) เพื่อคืนพื้นที่ทันทีหรือไม่?")
            .setPositiveButton("ล้างถังขยะถาวร") { _, _ ->
                val n = TrashManager.emptyTrash()
                Toast.makeText(this, "ลบถาวรแล้ว $n ไฟล์", Toast.LENGTH_SHORT).show()
                refreshTrashList()
            }
            .setNegativeButton("ยกเลิก", null)
            .show()
    }

    private fun refreshTrashList() {
        listContainer.removeAllViews()
        if (!TrashManager.hasAllFilesAccess()) {
            summaryTv.text = "⚠️ ยังไม่ได้เปิดสิทธิ์ All Files Access — แตะด้านล่างเพื่อเปิดใช้งานถังขยะ LanBeam"
            quotaBar.progress = 0
            val grantBtn = makeBtn("🔓 เปิดสิทธิ์ All Files Access", "#2563EB").apply {
                setOnClickListener {
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                        val intent = Intent(Settings.ACTION_MANAGE_APP_ALL_FILES_ACCESS_PERMISSION).apply {
                            data = Uri.parse("package:$packageName")
                        }
                        startActivity(intent)
                    }
                }
            }
            listContainer.addView(grantBtn)
            return
        }

        val sum = TrashManager.getSummary(this)
        val pct = if (sum.quotaBytes > 0) ((sum.usedBytes * 100L) / sum.quotaBytes).toInt().coerceIn(0, 100) else 0
        quotaBar.progress = pct
        summaryTv.text = "ในถังขยะมี ${sum.count} ไฟล์ • ใช้ไป ${TrashManager.formatBytes(sum.usedBytes)} / โควต้า ${TrashManager.formatBytes(sum.quotaBytes)} ($pct%)\nพื้นที่ว่างเครื่อง: ${TrashManager.formatBytes(sum.freeStorageBytes)}"

        val entries = TrashManager.listEntries()
        if (entries.isEmpty()) {
            listContainer.addView(TextView(this).apply {
                text = "ถังขยะว่างเปล่า ✨"
                gravity = Gravity.CENTER
                setTextColor(Color.parseColor("#64748B"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
                setPadding(0, dp(32), 0, dp(32))
            })
            return
        }

        val df = SimpleDateFormat("dd/MM HH:mm", Locale.getDefault())
        for (e in entries) {
            val itemCard = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                background = roundedBg("#12192E", "#253358", 12)
                setPadding(dp(12), dp(10), dp(12), dp(10))
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply { bottomMargin = dp(10) }
            }
            itemCard.addView(TextView(this).apply {
                text = "📄 ${e.displayName}"
                setTextColor(Color.parseColor("#E8EEFC"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
                typeface = Typeface.DEFAULT_BOLD
            })
            itemCard.addView(TextView(this).apply {
                text = "${TrashManager.formatBytes(e.size)} • ลบเมื่อ ${df.format(Date(e.trashedAt))}\nเดิม: ${e.originalPath}"
                setTextColor(Color.parseColor("#93A4C9"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f)
                setPadding(0, dp(3), 0, dp(8))
            })
            val row = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
            val restoreBtn = makeBtn("↩️ กู้คืนที่เดิม", "#0F766E").apply {
                layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply {
                    marginEnd = dp(8)
                }
                setOnClickListener {
                    val (ok, msg) = TrashManager.restoreEntry(this@TrashActivity, e.id)
                    Toast.makeText(this@TrashActivity, msg, Toast.LENGTH_SHORT).show()
                    if (ok) refreshTrashList()
                }
            }
            val delBtn = makeBtn("🗑️ ลบถาวร", "#7F1D1D").apply {
                layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
                setOnClickListener {
                    TrashManager.deleteEntryPermanently(e.id)
                    refreshTrashList()
                }
            }
            row.addView(restoreBtn)
            row.addView(delBtn)
            itemCard.addView(row)
            listContainer.addView(itemCard)
        }
    }
}
