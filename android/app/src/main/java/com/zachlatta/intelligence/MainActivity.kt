package com.zachlatta.intelligence

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.webkit.WebView
import android.widget.Button
import android.widget.TextView
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.launch

class MainActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var webView: WebView
    private lateinit var statusText: TextView
    private lateinit var configurator: WebViewConfigurator

    private var loadedServerUrl: String = ""
    private var currentConversationId: String? = null

    companion object {
        const val EXTRA_TARGET_URL = "target_url"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        const val EXTRA_SERVER_URL = "server_url"
        private const val REQ_INITIAL_PERMS = 4101
        private const val ACTIVITY_KEY = "main"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_main)
        SystemInsets.apply(findViewById(R.id.main_root))

        prefs = AppPrefs(this)
        BubbleNotificationManager(this).ensureChannels()

        // Allow optional server_url intent extra ONLY during first-time setup (when blank)
        // so third-party intents cannot hijack an already-configured server URL.
        if (prefs.serverUrl.isBlank()) {
            intent.getStringExtra(EXTRA_SERVER_URL)?.let { raw ->
                UrlNormalizer.normalizeServerUrl(raw)?.let { normalized ->
                    prefs.serverUrl = normalized
                }
            }
        }

        webView = findViewById(R.id.main_webview)
        statusText = findViewById(R.id.stream_status_text)

        findViewById<Button>(R.id.btn_reload).setOnClickListener {
            webView.reload()
        }
        findViewById<Button>(R.id.btn_settings).setOnClickListener {
            startActivity(Intent(this, SettingsActivity::class.java))
        }

        configurator = WebViewConfigurator(
            activity = this,
            serverUrlProvider = { prefs.serverUrl },
            onUrlChanged = { url ->
                currentConversationId = UrlNormalizer.conversationIdFromUrl(url)
                ActiveConversationTracker.setVisible(ACTIVITY_KEY, currentConversationId)
            },
        )
        configurator.configure(webView)

        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (webView.canGoBack()) {
                    webView.goBack()
                } else {
                    isEnabled = false
                    onBackPressedDispatcher.onBackPressed()
                }
            }
        })

        lifecycleScope.launch {
            ActiveConversationTracker.streamStatus.collect { status ->
                statusText.text = "Bubbles: $status"
            }
        }

        requestNeededPermissions()
        loadInitialPage(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        if (prefs.serverUrl.isBlank()) {
            intent.getStringExtra(EXTRA_SERVER_URL)?.let { raw ->
                UrlNormalizer.normalizeServerUrl(raw)?.let { normalized ->
                    prefs.serverUrl = normalized
                }
            }
        }
        val server = prefs.serverUrl
        if (server.isBlank()) return
        val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent.getStringExtra(EXTRA_TARGET_URL))
        if (safeTarget != null) {
            configurator.loadUrl(safeTarget)
        } else if (server != loadedServerUrl) {
            loadedServerUrl = server
            configurator.loadUrl(loadedServerUrl)
        }
    }

    override fun onResume() {
        super.onResume()
        ActiveConversationTracker.setVisible(ACTIVITY_KEY, currentConversationId)
        val server = prefs.serverUrl
        if (server.isBlank()) {
            startActivity(Intent(this, SettingsActivity::class.java))
            return
        }
        if (loadedServerUrl != server) {
            loadedServerUrl = server
            configurator.loadUrl(server)
        }
        NotificationStreamService.start(this)
    }

    override fun onPause() {
        ActiveConversationTracker.clearVisible(ACTIVITY_KEY)
        super.onPause()
    }

    override fun onDestroy() {
        ActiveConversationTracker.clearVisible(ACTIVITY_KEY)
        configurator.destroy()
        webView.destroy()
        super.onDestroy()
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        if (configurator.onRequestPermissionsResult(requestCode, grantResults)) {
            return
        }
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
    }

    private fun loadInitialPage(intent: Intent?) {
        val server = prefs.serverUrl
        if (server.isBlank()) {
            startActivity(Intent(this, SettingsActivity::class.java))
            return
        }
        loadedServerUrl = server
        val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent?.getStringExtra(EXTRA_TARGET_URL))
        configurator.loadUrl(safeTarget ?: server)
        NotificationStreamService.start(this)
    }

    private fun requestNeededPermissions() {
        val missing = mutableListOf<String>()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            missing.add(Manifest.permission.POST_NOTIFICATIONS)
        }
        if (ContextCompat.checkSelfPermission(this, Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            missing.add(Manifest.permission.RECORD_AUDIO)
        }
        if (missing.isNotEmpty()) {
            ActivityCompat.requestPermissions(this, missing.toTypedArray(), REQ_INITIAL_PERMS)
        }
    }
}
