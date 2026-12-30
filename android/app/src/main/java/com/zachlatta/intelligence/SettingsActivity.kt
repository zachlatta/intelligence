package com.zachlatta.intelligence

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.launch

class SettingsActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var urlInput: EditText
    private lateinit var suppressCheck: CheckBox
    private lateinit var quietStartInput: EditText
    private lateinit var quietEndInput: EditText
    private var quietForRow: QuietForRow? = null
    private lateinit var statusText: TextView
    private lateinit var bubbleSettingsLine: TextView
    private lateinit var feedbackText: TextView

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_settings)

        prefs = AppPrefs(this)
        urlInput = findViewById(R.id.input_server_url)
        suppressCheck = findViewById(R.id.checkbox_suppress_web_push)
        quietStartInput = findViewById(R.id.input_quiet_start)
        quietEndInput = findViewById(R.id.input_quiet_end)
        statusText = findViewById(R.id.text_status)
        bubbleSettingsLine = findViewById(R.id.text_bubble_settings)
        feedbackText = findViewById(R.id.text_feedback)

        urlInput.setText(prefs.serverUrl)
        suppressCheck.isChecked = prefs.suppressPhoneWebPush
        quietStartInput.setText(QuietWindow.formatHHMM(prefs.quietStartMinutes))
        quietEndInput.setText(QuietWindow.formatHHMM(prefs.quietEndMinutes))

        if (BuildConfig.BOTS_ONLY) quietForRow = QuietForRow(this, savedInstanceState)

        bubbleSettingsLine.setOnClickListener {
            try {
                startActivity(ConversationNotifier.bubbleSettingsIntent(this))
            } catch (_: Exception) {
                feedbackText.text = "Unable to open Android bubble settings on this device."
            }
        }
        refreshBubbleSettingsLine()

        lifecycleScope.launch {
            ActiveConversationTracker.streamStatus.collect { status ->
                statusText.text = "Stream status: $status"
            }
        }

        findViewById<Button>(R.id.btn_save_open).setOnClickListener {
            val normalized = UrlNormalizer.normalizeServerUrl(urlInput.text.toString())
            if (normalized == null) {
                feedbackText.text = "Enter a valid http:// or https:// server URL."
                return@setOnClickListener
            }
            val startMin = QuietWindow.parseHHMM(quietStartInput.text.toString())
            val endMin = QuietWindow.parseHHMM(quietEndInput.text.toString())
            if (startMin == null || endMin == null) {
                feedbackText.text = "Enter quiet hours in 24-hour HH:MM format (for example 23:00 and 08:00)."
                return@setOnClickListener
            }
            // The stream is opened with these two; a new one for anything else would only cut a good one.
            val streamChanged = normalized != prefs.serverUrl || suppressCheck.isChecked != prefs.suppressPhoneWebPush
            prefs.serverUrl = normalized
            prefs.suppressPhoneWebPush = suppressCheck.isChecked
            prefs.quietStartMinutes = startMin
            prefs.quietEndMinutes = endMin
            AlertRuntime.coordinator(this).onTimezoneOrSettingsChanged()
            NotificationStreamService.start(this, forceReconnect = streamChanged)
            startActivity(
                Intent(this, MainActivity::class.java).apply {
                    flags = Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP
                },
            )
            finish()
        }

        findViewById<Button>(R.id.btn_permissions).setOnClickListener {
            val perms = mutableListOf(Manifest.permission.RECORD_AUDIO)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                perms.add(Manifest.permission.POST_NOTIFICATIONS)
            }
            ActivityCompat.requestPermissions(this, perms.toTypedArray(), 4201)
        }

        findViewById<Button>(R.id.btn_reconnect).setOnClickListener {
            prefs.suppressPhoneWebPush = suppressCheck.isChecked
            NotificationStreamService.start(this, forceReconnect = true)
            feedbackText.text = "Reconnecting notification stream…"
        }

    }

    override fun onResume() {
        super.onResume()
        quietForRow?.onResume()
        refreshBubbleSettingsLine()
    }

    override fun onPause() {
        quietForRow?.onPause()
        super.onPause()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        quietForRow?.onSaveInstanceState(outState)
    }

    override fun onDestroy() {
        quietForRow?.onDestroy()
        super.onDestroy()
    }

    private fun refreshBubbleSettingsLine() {
        bubbleSettingsLine.text = ConversationNotifier(this).describeBubbleSettings()
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        val hasMic = ContextCompat.checkSelfPermission(this, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
        val hasNotif = Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU ||
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED
        feedbackText.text = "Permissions — Notifications: ${if (hasNotif) "granted" else "missing"}, Mic: ${if (hasMic) "granted" else "missing"}"
    }
}
