package com.zachlatta.intelligence

import android.content.Intent
import android.os.Bundle
import android.view.KeyEvent
import android.view.MotionEvent
import android.webkit.WebView
import android.widget.FrameLayout
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.LocusIdCompat
import java.time.Instant
import java.util.UUID

/**
 * Resizeable, embeddable activity hosted inside an Android notification bubble for a single bot
 * chat (/bots/<slug>). Shares session cookies with MainActivity and uses WebViewConfigurator for
 * typing, sending, file attachments, downloads, voice dictation, haptics, and approval cards.
 */
class BubbleActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var webView: WebView
    private lateinit var configurator: WebViewConfigurator
    private lateinit var opening: ChatOpening
    private lateinit var backCallback: OnBackPressedCallback

    private val windowKey = "bubble-" + UUID.randomUUID().toString()
    private var initialConversationId: String? = null
    private var initialUrlConversationId: String? = null
    private var currentUrlConversationId: String? = null
    private var loadedUrl: String = ""
    private var pendingReloadUrl: String? = null
    private var isWindowResumed: Boolean = false

    companion object {
        const val EXTRA_TARGET_URL = "target_url"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        private const val STATE_LEFT_BY_PERSON = "left_by_person"
        private const val STATE_BY_CONFIGURATION = "by_configuration"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_bubble)
        SystemInsets.apply(findViewById(R.id.bubble_root))

        prefs = AppPrefs(this)
        opening = ChatOpening(isBubble = true, now = { Instant.now() }, screenWakes = ScreenWake.of(this)::explainsNow)
        opening.created(
            recreated = savedInstanceState != null,
            byConfiguration = savedInstanceState?.getBoolean(STATE_BY_CONFIGURATION) == true,
            leftByPerson = savedInstanceState?.getBoolean(STATE_LEFT_BY_PERSON) == true,
        )
        webView = findViewById(R.id.bubble_webview)

        configurator = WebViewConfigurator(
            activity = this,
            serverUrlProvider = { prefs.serverUrl },
            openExternalInNewTask = true,
            onAddress = { url -> handleNavigation(url) },
            onUrlChanged = { url -> handleNavigation(url) },
            onRenderProcessDied = { recoverFromRendererDeath() },
        )
        configurator.configure(webView)

        backCallback = object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (webView.canGoBack()) {
                    personTouched()
                    webView.goBack()
                } else {
                    isEnabled = false
                    onBackPressedDispatcher.onBackPressed()
                    // Android keeps a collapsed BubbleActivity alive rather than destroying it;
                    // re-enable right away (and in onResume) so Back still navigates WebView
                    // history after the user reopens this bubble.
                    isEnabled = true
                }
            }
        }
        onBackPressedDispatcher.addCallback(this, backCallback)

        applyIntent(intent, initialLoad = true)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        applyIntent(intent, initialLoad = false)
    }

    override fun onResume() {
        super.onResume()
        isWindowResumed = true
        opening.resumed()
        backCallback.isEnabled = true
        val reload = pendingReloadUrl
        if (!reload.isNullOrBlank()) {
            pendingReloadUrl = null
            loadedUrl = reload
            configurator.loadUrl(reload)
        }
        publishVisibilityAndClearExtraNotices()
        if (prefs.serverUrl.isNotBlank()) {
            NotificationStreamService.start(this)
        }
    }

    override fun onPause() {
        isWindowResumed = false
        ScreenWake.checkOff(this)
        opening.paused()
        ActiveConversationTracker.clearVisible(windowKey)
        super.onPause()
    }

    override fun onStop() {
        opening.stopped(byConfiguration = isChangingConfigurations)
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
            publishVisibilityAndClearExtraNotices()
        }
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putBoolean(STATE_LEFT_BY_PERSON, opening.leftByPerson)
        outState.putBoolean(STATE_BY_CONFIGURATION, isChangingConfigurations)
    }

    override fun dispatchTouchEvent(event: MotionEvent): Boolean {
        if (event.actionMasked == MotionEvent.ACTION_DOWN) personTouched()
        return super.dispatchTouchEvent(event)
    }

    override fun dispatchKeyEvent(event: KeyEvent): Boolean {
        // Not the volume, media or power keys.
        if (event.action == KeyEvent.ACTION_DOWN && !event.isSystem) personTouched()
        return super.dispatchKeyEvent(event)
    }

    private fun personTouched() {
        val openedAt = opening.touched() ?: return
        if (isWindowResumed) clearShownNotices(openedAt)
    }

    override fun onDestroy() {
        isWindowResumed = false
        ActiveConversationTracker.clearVisible(windowKey)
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

    private fun applyIntent(intent: Intent?, initialLoad: Boolean) {
        val server = prefs.serverUrl
        if (server.isBlank()) {
            finish()
            return
        }
        val convId = intent?.getStringExtra(EXTRA_CONVERSATION_ID)?.trim()?.takeIf { it.isNotEmpty() }
        val targetUrl = UrlNormalizer.validatedTargetUrl(server, intent?.getStringExtra(EXTRA_TARGET_URL))
            ?: UrlNormalizer.startUrl(server, "/bots")
        val urlConvId = UrlNormalizer.conversationIdFromUrl(targetUrl)

        if (convId != null) {
            initialConversationId = convId
            ActiveConversationTracker.registerBotAlias(convId, urlConvId)
            ActivityCompat.setLocusContext(this, LocusIdCompat(convId), null)
        }
        if (urlConvId != null) {
            initialUrlConversationId = urlConvId
            if (currentUrlConversationId == null) {
                currentUrlConversationId = urlConvId
            }
        }

        // Only load when opening for the first time or switching to a different conversation/URL.
        val sameBotAlreadyOpen = !initialLoad &&
            loadedUrl.isNotBlank() &&
            urlConvId != null &&
            urlConvId == currentUrlConversationId
        if (!sameBotAlreadyOpen && targetUrl != loadedUrl) {
            loadedUrl = targetUrl
            configurator.loadUrl(targetUrl)
        }
        if (isWindowResumed) {
            publishVisibilityAndClearExtraNotices()
        }
    }

    private fun handleNavigation(url: String) {
        loadedUrl = url
        val navConvId = UrlNormalizer.conversationIdFromUrl(url)
        currentUrlConversationId = navConvId
        if (isWindowResumed) {
            publishVisibilityAndClearExtraNotices()
        }
    }

    private fun activeConversationIds(): Set<String> {
        val ids = mutableSetOf<String>()
        val cur = currentUrlConversationId
        if (cur != null) {
            ids.addAll(ActiveConversationTracker.aliasesFor(cur))
            if (cur == initialUrlConversationId && initialConversationId != null) {
                ids.add(initialConversationId!!)
            }
        } else if (initialConversationId != null && loadedUrl.isBlank()) {
            ids.addAll(ActiveConversationTracker.aliasesFor(initialConversationId!!))
        }
        return ids
    }

    private fun publishVisibilityAndClearExtraNotices() {
        val ids = activeConversationIds()
        val openedAt = opening.shown(currentUrlConversationId ?: ids.firstOrNull())
        if (ids.isEmpty()) {
            ActiveConversationTracker.clearVisible(windowKey)
            return
        }
        ActiveConversationTracker.setWindowVisible(windowKey, ids, isBubble = true)
        clearShownNotices(openedAt)
    }

    /**
     * Clears the bot's pending notices, and stops its alarm (an emergency's only if a person brought the
     * chat to the front, at [openedAt]), while keeping the open bubble's own live host notification
     * alive (and durably marked read so later ordinary messages can take over the bubble once collapsed).
     */
    private fun clearShownNotices(openedAt: Instant?) {
        val coord = AlertRuntime.coordinator(this)
        for (id in activeConversationIds()) {
            coord.onBubbleVisible(id, openedAt)
        }
    }

    /**
     * All open bubbles (and MainActivity) share Android System WebView's single sandboxed renderer
     * process. When Android kills that renderer under memory pressure, rebuild this bubble's
     * WebView in-place so the bubble stays open instead of vanishing: reload immediately if this
     * bubble is currently resumed, or defer until next [onResume] for collapsed/background bubbles.
     */
    private fun recoverFromRendererDeath() {
        if (isFinishing || isDestroyed) return
        val root = findViewById<FrameLayout>(R.id.bubble_root) ?: return
        val server = prefs.serverUrl
        val urlToReload = loadedUrl.ifBlank {
            if (server.isBlank()) "" else UrlNormalizer.startUrl(server, "/bots")
        }
        configurator.destroy()
        root.removeView(webView)
        webView.destroy()

        val fresh = WebView(this).apply {
            id = R.id.bubble_webview
            layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.MATCH_PARENT,
            )
        }
        root.addView(fresh)
        webView = fresh
        configurator.configure(webView)

        if (isWindowResumed && urlToReload.isNotBlank()) {
            pendingReloadUrl = null
            loadedUrl = urlToReload
            configurator.loadUrl(urlToReload)
        } else {
            pendingReloadUrl = urlToReload
        }
    }
}
