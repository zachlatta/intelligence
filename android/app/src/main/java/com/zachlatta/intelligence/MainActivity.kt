package com.zachlatta.intelligence

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import android.webkit.CookieManager
import android.webkit.WebView
import android.widget.FrameLayout
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat

class MainActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var webView: WebView
    private lateinit var configurator: WebViewConfigurator
    private val opening = ChatOpening(SystemClock::uptimeMillis)
    private var quietForBar: QuietForBar? = null

    private var loadedServerUrl: String = ""
    private var currentConversationId: String? = null
    private var lastLoadedUrl: String = ""
    private var pendingReloadUrl: String? = null
    private var isWindowResumed: Boolean = false

    companion object {
        const val EXTRA_TARGET_URL = "target_url"
        const val EXTRA_SERVER_URL = "server_url"
        /**
         * This activity under a second name that only the app's own notices and shortcuts can use: the
         * manifest does not export it, so Android refuses it to other apps, which can all start this
         * activity by its own name.
         */
        const val NOTICE_OPEN = "com.zachlatta.intelligence.NoticeOpen"
        /** A notification button's tap: POST [EXTRA_ACTION_URL], then open the page it names. */
        const val ACTION_NOTIFICATION_BUTTON = "${BuildConfig.APPLICATION_ID}.NOTIFICATION_BUTTON"
        const val EXTRA_ACTION_URL = "action_url"
        const val EXTRA_NOTIFICATION_ID = "notification_id"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        const val EXTRA_EVENT_IDS = "event_ids"
        private const val REQ_INITIAL_PERMS = 4101
        private const val ACTIVITY_KEY = "main"
        private const val STATE_LEFT_BY_PERSON = "left_by_person"
        private const val STATE_REBUILT = "rebuilt"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_main)
        SystemInsets.apply(findViewById(R.id.main_root))

        prefs = AppPrefs(this)
        if (savedInstanceState == null) {
            opening.created(byPerson = isNoticeOpen(intent))
        } else {
            opening.recreated(
                rebuiltInPlace = savedInstanceState.getBoolean(STATE_REBUILT),
                leftByPerson = savedInstanceState.getBoolean(STATE_LEFT_BY_PERSON),
            )
        }
        if (prefs.lastAppVersionCode == 0) {
            prefs.lastAppVersionCode = BuildConfig.VERSION_CODE
        }
        ConversationNotifier(this).apply {
            ensureChannels()
            pruneLegacyShortcuts()
        }
        // A window that Android builds anew has the intent it once started with: a notice tapped long ago.
        if (savedInstanceState == null) handleOpenedNotification(intent)
        if (BuildConfig.BOTS_ONLY) quietForBar = QuietForBar(this)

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
            onAddress = { url -> handlePageAddress(url) },
            onUrlChanged = { url ->
                handlePageAddress(url)
                val server = prefs.serverUrl
                if (UrlNormalizer.shouldRedirectHomeToBots(server, url, BuildConfig.BOTS_ONLY)) {
                    val cookies = CookieManager.getInstance().getCookie(server).orEmpty()
                    if (cookies.contains("intelligence_session=")) {
                        configurator.loadUrl(defaultStartUrl(server))
                    }
                }
            },
            onRenderProcessDied = { recoverFromRendererDeath() },
            onSelection = { move, at -> selected(move.from, move.to, at) },
            onTouch = { at -> openedChat(opening.touched(at)) },
        )
        configurator.configure(webView)

        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (BuildConfig.BOTS_ONLY && UrlNormalizer.isBotsRootUrl(prefs.serverUrl, webView.url)) {
                    finish()
                    return
                }
                if (webView.canGoBack()) {
                    goBack()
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
        opening.newIntent(byPerson = isNoticeOpen(intent))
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
        val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent.getStringExtra(EXTRA_TARGET_URL))
        // The tap opens this page, not the chat that is still on screen until it loads.
        if (safeTarget != null) handlePageAddress(safeTarget)
        if (performNotificationButton(server, intent)) return
        if (safeTarget != null) {
            configurator.loadUrl(safeTarget)
        } else if (server != loadedServerUrl) {
            loadedServerUrl = server
            configurator.loadUrl(defaultStartUrl(loadedServerUrl))
        }
    }

    override fun onResume() {
        super.onResume()
        isWindowResumed = true
        opening.resumed()
        quietForBar?.onResume()
        publishMainVisibility()
        val server = prefs.serverUrl
        if (server.isBlank()) {
            startActivity(Intent(this, SettingsActivity::class.java))
            return
        }
        val reload = pendingReloadUrl
        if (!reload.isNullOrBlank()) {
            pendingReloadUrl = null
            loadedServerUrl = server
            configurator.loadUrl(reload)
        } else if (loadedServerUrl != server) {
            loadedServerUrl = server
            configurator.loadUrl(defaultStartUrl(server))
        }
        NotificationStreamService.start(this)
    }

    override fun onPause() {
        quietForBar?.onPause()
        isWindowResumed = false
        opening.paused()
        ActiveConversationTracker.clearVisible(ACTIVITY_KEY)
        super.onPause()
    }

    override fun onStop() {
        opening.stopped(toRebuild = isChangingConfigurations)
        super.onStop()
    }

    override fun onUserLeaveHint() {
        super.onUserLeaveHint()
        opening.leaving()
    }

    override fun onTopResumedActivityChanged(isTopResumedActivity: Boolean) {
        super.onTopResumedActivityChanged(isTopResumedActivity)
        if (!isTopResumedActivity) {
            opening.topLost()
        } else if (opening.topRegained() && isWindowResumed) {
            publishMainVisibility()
        }
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putBoolean(STATE_LEFT_BY_PERSON, opening.leftByPerson)
        outState.putBoolean(STATE_REBUILT, opening.isRebuilt)
    }

    /** A person went to another page, by a choice in the page or by Back. */
    private fun selected(from: String?, to: String?, at: Long) =
        openedChat(opening.selected(UrlNormalizer.chatFromUrl(from), UrlNormalizer.chatFromUrl(to), at))

    /** A person opened the chat on screen, at [at] (null: they did not). */
    private fun openedChat(at: Long?) {
        if (at != null && isWindowResumed) clearShownNotices(at)
    }

    /** Back in the page, as a person's choice of the page before. */
    private fun goBack() {
        val pages = webView.copyBackForwardList()
        selected(webView.url, pages.getItemAtIndex(pages.currentIndex - 1)?.url, SystemClock.uptimeMillis())
        webView.goBack()
    }

    override fun onDestroy() {
        isWindowResumed = false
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
     * Handles a notification button's tap (Retry): POSTs the button's route with the session cookie
     * off the main thread, then loads the page it names (the new run) or the notice's page. The
     * notice itself is already cleared, as for any tap ([handleOpenedNotification]). Returns false
     * when [intent] is not a button tap. The tap is handled once: the intent loses its action URL, so
     * a recreated activity does not retry again.
     */
    private fun performNotificationButton(server: String, intent: Intent?): Boolean {
        if (intent?.action != ACTION_NOTIFICATION_BUTTON || !isNoticeOpen(intent)) return false
        val actionUrl = intent.getStringExtra(EXTRA_ACTION_URL) ?: return false
        intent.removeExtra(EXTRA_ACTION_URL)
        val fallback = intent.getStringExtra(EXTRA_TARGET_URL)
        val cookie = CookieManager.getInstance().getCookie(server).orEmpty()
        Thread {
            val page = NotificationActions.perform(server, actionUrl, cookie, fallback)
            runOnUiThread {
                if (!isDestroyed) configurator.loadUrl(page)
            }
        }.start()
        return true
    }

    /** Clears the notice whose tap, or whose button's tap, opened the app, and stops its alarm. */
    private fun handleOpenedNotification(intent: Intent?) {
        if (intent == null || !isNoticeOpen(intent)) return
        val openedAt = SystemClock.uptimeMillis()
        val notifId = intent.getIntExtra(EXTRA_NOTIFICATION_ID, -1)
        val convId = intent.getStringExtra(EXTRA_CONVERSATION_ID)
        val eventIds = intent.getLongArrayExtra(EXTRA_EVENT_IDS)?.toSet().orEmpty()
        if (notifId >= 0 || !convId.isNullOrBlank() || eventIds.isNotEmpty()) {
            AlertRuntime.coordinator(this).onNotificationOpened(convId, notifId, eventIds, openedAt)
            intent.removeExtra(EXTRA_NOTIFICATION_ID)
            intent.removeExtra(EXTRA_CONVERSATION_ID)
            intent.removeExtra(EXTRA_EVENT_IDS)
        }
    }

    /** Whether a tap on one of the app's notices or shortcuts sent [intent], and not any app. */
    private fun isNoticeOpen(intent: Intent?): Boolean = intent?.component?.className == NOTICE_OPEN

    private fun handlePageAddress(url: String) {
        if (url.isNotBlank()) lastLoadedUrl = url
        currentConversationId = UrlNormalizer.conversationIdFromUrl(url)
        if (isWindowResumed) {
            publishMainVisibility()
        }
    }

    private fun publishMainVisibility() {
        val conv = currentConversationId
        // Until the first page is there the window shows nothing yet that could have been opened.
        val openedAt = if (lastLoadedUrl.isBlank()) null else opening.shown(UrlNormalizer.chatFromUrl(lastLoadedUrl))
        if (conv.isNullOrBlank()) {
            ActiveConversationTracker.clearVisible(ACTIVITY_KEY)
            return
        }
        ActiveConversationTracker.setWindowVisible(ACTIVITY_KEY, ActiveConversationTracker.aliasesFor(conv), isBubble = false)
        clearShownNotices(openedAt)
    }

    /** Clears the notices of the chat on screen, which a person brought there at [openedAt], if one did. */
    private fun clearShownNotices(openedAt: Long?) {
        val conv = currentConversationId?.takeIf { it.isNotBlank() } ?: return
        val coord = AlertRuntime.coordinator(this)
        for (id in ActiveConversationTracker.aliasesFor(conv)) {
            coord.onConversationVisible(id, openedAt)
        }
    }

    private fun recoverFromRendererDeath() {
        if (isFinishing || isDestroyed) return
        val host = findViewById<FrameLayout>(R.id.main_web_host) ?: return
        val server = prefs.serverUrl
        val urlToReload = lastLoadedUrl.ifBlank {
            if (server.isBlank()) "" else defaultStartUrl(server)
        }
        configurator.destroy()
        host.removeView(webView)
        webView.destroy()

        val fresh = WebView(this).apply {
            id = R.id.main_webview
            layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.MATCH_PARENT,
            )
        }
        host.addView(fresh)
        webView = fresh
        configurator.configure(webView)

        if (isWindowResumed && urlToReload.isNotBlank()) {
            pendingReloadUrl = null
            configurator.loadUrl(urlToReload)
        } else {
            pendingReloadUrl = urlToReload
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
