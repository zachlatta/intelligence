package com.zachlatta.intelligence

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.webkit.CookieManager
import android.webkit.WebView
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat

class MainActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var webView: WebView
    private lateinit var configurator: WebViewConfigurator

    private var loadedServerUrl: String = ""
    private var currentConversationId: String? = null

    companion object {
        const val EXTRA_TARGET_URL = "target_url"
        const val EXTRA_SERVER_URL = "server_url"
        /** A notification button's tap: POST [EXTRA_ACTION_URL], then open the page it names. */
        const val ACTION_NOTIFICATION_BUTTON = "${BuildConfig.APPLICATION_ID}.NOTIFICATION_BUTTON"
        const val EXTRA_ACTION_URL = "action_url"
        const val EXTRA_NOTIFICATION_ID = "notification_id"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        const val EXTRA_EVENT_IDS = "event_ids"
        private const val REQ_INITIAL_PERMS = 4101
        private const val ACTIVITY_KEY = "main"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_main)
        SystemInsets.apply(findViewById(R.id.main_root))

        prefs = AppPrefs(this)
        if (prefs.lastAppVersionCode == 0) {
            prefs.lastAppVersionCode = BuildConfig.VERSION_CODE
        }
        ConversationNotifier(this).apply {
            ensureChannels()
            removeBubbleShortcuts()
        }
        handleOpenedNotification(intent)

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

        configurator = WebViewConfigurator(
            activity = this,
            serverUrlProvider = { prefs.serverUrl },
            onAddress = { url ->
                currentConversationId = UrlNormalizer.conversationIdFromUrl(url)
                ActiveConversationTracker.setVisible(ACTIVITY_KEY, currentConversationId)
                currentConversationId?.let { AlertRuntime.coordinator(this).onConversationVisible(it) }
            },
            onUrlChanged = { url ->
                currentConversationId = UrlNormalizer.conversationIdFromUrl(url)
                ActiveConversationTracker.setVisible(ACTIVITY_KEY, currentConversationId)
                currentConversationId?.let { AlertRuntime.coordinator(this).onConversationVisible(it) }
                val server = prefs.serverUrl
                if (UrlNormalizer.shouldRedirectHomeToBots(server, url, BuildConfig.BOTS_ONLY)) {
                    val cookies = CookieManager.getInstance().getCookie(server).orEmpty()
                    if (cookies.contains("intelligence_session=")) {
                        configurator.loadUrl(defaultStartUrl(server))
                    }
                }
            },
        )
        configurator.configure(webView)

        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (BuildConfig.BOTS_ONLY && UrlNormalizer.isBotsRootUrl(prefs.serverUrl, webView.url)) {
                    finish()
                    return
                }
                if (webView.canGoBack()) {
                    webView.goBack()
                } else {
                    isEnabled = false
                    onBackPressedDispatcher.onBackPressed()
                }
            }
        })

        requestNeededPermissions()
        loadInitialPage(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleOpenedNotification(intent)
        if (prefs.serverUrl.isBlank()) {
            intent.getStringExtra(EXTRA_SERVER_URL)?.let { raw ->
                UrlNormalizer.normalizeServerUrl(raw)?.let { normalized ->
                    prefs.serverUrl = normalized
                }
            }
        }
        val server = prefs.serverUrl
        if (server.isBlank()) return
        if (performNotificationButton(server, intent)) return
        val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent.getStringExtra(EXTRA_TARGET_URL))
        if (safeTarget != null) {
            configurator.loadUrl(safeTarget)
        } else if (server != loadedServerUrl) {
            loadedServerUrl = server
            configurator.loadUrl(defaultStartUrl(loadedServerUrl))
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
            configurator.loadUrl(defaultStartUrl(server))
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

    private fun defaultStartUrl(server: String): String =
        UrlNormalizer.startUrl(server, BuildConfig.START_PATH)

    private fun loadInitialPage(intent: Intent?) {
        val server = prefs.serverUrl
        if (server.isBlank()) {
            startActivity(Intent(this, SettingsActivity::class.java))
            return
        }
        loadedServerUrl = server
        if (!performNotificationButton(server, intent)) {
            val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent?.getStringExtra(EXTRA_TARGET_URL))
            configurator.loadUrl(safeTarget ?: defaultStartUrl(server))
        }
        NotificationStreamService.start(this)
    }

    /**
     * Handles a notification button's tap (Retry): clears the notice, POSTs the button's route with
     * the session cookie off the main thread, then loads the page it names (the new run) or the
     * notice's page. Returns false when [intent] is not a button tap. The tap is handled once: the
     * intent loses its action URL, so a recreated activity does not retry again.
     */
    private fun performNotificationButton(server: String, intent: Intent?): Boolean {
        if (intent?.action != ACTION_NOTIFICATION_BUTTON) return false
        val actionUrl = intent.getStringExtra(EXTRA_ACTION_URL) ?: return false
        intent.removeExtra(EXTRA_ACTION_URL)
        val fallback = intent.getStringExtra(EXTRA_TARGET_URL)
        val notificationId = intent.getIntExtra(EXTRA_NOTIFICATION_ID, -1)
        if (notificationId >= 0) {
            AlertRuntime.coordinator(this).onNotificationOpened(
                conversationId = intent.getStringExtra(EXTRA_CONVERSATION_ID),
                notificationId = notificationId,
                eventIds = intent.getLongArrayExtra(EXTRA_EVENT_IDS)?.toSet().orEmpty(),
            )
            NotificationManagerCompat.from(this).cancel(notificationId)
        }
        val cookie = CookieManager.getInstance().getCookie(server).orEmpty()
        Thread {
            val page = NotificationActions.perform(server, actionUrl, cookie, fallback)
            runOnUiThread {
                if (!isDestroyed) configurator.loadUrl(page)
            }
        }.start()
        return true
    }

    private fun handleOpenedNotification(intent: Intent?) {
        if (intent == null) return
        val notifId = intent.getIntExtra(EXTRA_NOTIFICATION_ID, -1)
        val convId = intent.getStringExtra(EXTRA_CONVERSATION_ID)
        val eventIds = intent.getLongArrayExtra(EXTRA_EVENT_IDS)?.toSet().orEmpty()
        if (notifId >= 0 || !convId.isNullOrBlank() || eventIds.isNotEmpty()) {
            AlertRuntime.coordinator(this).onNotificationOpened(convId, notifId, eventIds)
            intent.removeExtra(EXTRA_NOTIFICATION_ID)
            intent.removeExtra(EXTRA_CONVERSATION_ID)
            intent.removeExtra(EXTRA_EVENT_IDS)
        }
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
