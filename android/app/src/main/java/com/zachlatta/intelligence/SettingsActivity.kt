package com.zachlatta.intelligence

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.webkit.CookieManager
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody

class SettingsActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var urlInput: EditText
    private lateinit var suppressCheck: CheckBox
    private lateinit var statusText: TextView
    private lateinit var feedbackText: TextView

    private val httpClient = OkHttpClient()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_settings)

        prefs = AppPrefs(this)
        urlInput = findViewById(R.id.input_server_url)
        suppressCheck = findViewById(R.id.checkbox_suppress_web_push)
        statusText = findViewById(R.id.text_status)
        feedbackText = findViewById(R.id.text_feedback)

        urlInput.setText(prefs.serverUrl)
        suppressCheck.isChecked = prefs.suppressPhoneWebPush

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
            prefs.serverUrl = normalized
            prefs.suppressPhoneWebPush = suppressCheck.isChecked
            NotificationStreamService.start(this, forceReconnect = true)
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

        findViewById<Button>(R.id.btn_test_bubble).setOnClickListener {
            sendTestBubble()
        }
    }

    private fun sendTestBubble() {
        val server = prefs.serverUrl.trimEnd('/')
        if (server.isBlank()) {
            feedbackText.text = "Save a server URL first."
            return
        }
        val cookies = CookieManager.getInstance().getCookie(server).orEmpty()
        if (!cookies.contains("intelligence_session=")) {
            feedbackText.text = "Sign in to Intelligence first, then tap Send Test Bubble."
            return
        }
        feedbackText.text = "Sending test bubble…"
        lifecycleScope.launch {
            val result = withContext(Dispatchers.IO) {
                try {
                    val req = Request.Builder()
                        .url("$server/api/notifications/test")
                        .header("Cookie", cookies)
                        .header("Origin", server)
                        .post("{}".toRequestBody("application/json".toMediaType()))
                        .build()
                    httpClient.newCall(req).execute().use { resp ->
                        if (resp.isSuccessful) {
                            "Test bubble sent from server."
                        } else {
                            "Server returned HTTP ${resp.code}."
                        }
                    }
                } catch (e: Exception) {
                    "Request failed: ${e.message}"
                }
            }
            feedbackText.text = result
        }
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
