package com.zachlatta.intelligence

import android.content.Intent
import android.os.Bundle
import android.os.SystemClock
import android.webkit.WebView
import android.widget.FrameLayout
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.LocusIdCompat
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
    private val opening = ChatOpening(SystemClock::uptimeMillis)
    private var openedBefore: Set<Pair<Int, Long>> = emptySet()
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
        private const val BUBBLE_LOOKS = 10
        private const val BUBBLE_LOOK_MS = 200L
        private const val STATE_LEFT_BY_PERSON = "left_by_person"
        private const val STATE_REBUILT = "rebuilt"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_bubble)
        SystemInsets.apply(findViewById(R.id.bubble_root))

        prefs = AppPrefs(this)
        // Only opening the bubble starts this window: no other app can.
        if (savedInstanceState == null) {
            opening.created(byPerson = true)
        } else {
            opening.recreated(
                rebuiltInPlace = savedInstanceState.getBoolean(STATE_REBUILT),
                leftByPerson = savedInstanceState.getBoolean(STATE_LEFT_BY_PERSON),
            )
        }
        webView = findViewById(R.id.bubble_webview)

        configurator = WebViewConfigurator(
            activity = this,
            serverUrlProvider = { prefs.serverUrl },
            openExternalInNewTask = true,
            onAddress = { url -> handleNavigation(url) },
            onUrlChanged = { url -> handleNavigation(url) },
            onRenderProcessDied = { recoverFromRendererDeath() },
            onSelection = { selected(it.from, it.to, it.atUptimeMs) },
            onTouch = { openedChat(opening.confirmed()) },
        )
        configurator.configure(webView)

        backCallback = object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (webView.canGoBack()) {
                    goBack()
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
        if (savedInstanceState != null) openedBefore = openedBubbles()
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
        lookForOpenedBubble(0)
        if (prefs.serverUrl.isNotBlank()) {
            NotificationStreamService.start(this)
        }
    }

    override fun onPause() {
        isWindowResumed = false
        openedBefore = openedBubbles()
        opening.paused()
        ActiveConversationTracker.clearVisible(windowKey)
        super.onPause()
    }

    override fun onStop() {
        openedBefore = openedBubbles()
        opening.stopped(toRebuild = isChangingConfigurations)
        super.onStop()
    }

    override fun onUserLeaveHint() {
        super.onUserLeaveHint()
        opening.leaving()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putBoolean(STATE_LEFT_BY_PERSON, opening.leftByPerson)
        outState.putBoolean(STATE_REBUILT, opening.isRebuilt)
    }

    private fun openedBubbles(): Set<Pair<Int, Long>> =
        initialConversationId?.let { ConversationNotifier(this).openedBubbles(ActiveConversationTracker.aliasesFor(it)) }.orEmpty()

    /**
     * An open bubble that was only covered comes back just as a closed one that is tapped. Android marks the
     * notice of a tapped one, a moment after it shows the window; until then, or if it does not, the
     * emergency sounds until its chat is touched.
     */
    private fun lookForOpenedBubble(look: Int) {
        if (!isWindowResumed || !opening.isUnclear) return
        if ((openedBubbles() - openedBefore).isNotEmpty()) {
            openedChat(opening.confirmed())
        } else if (look < BUBBLE_LOOKS) {
            window.decorView.postDelayed({ lookForOpenedBubble(look + 1) }, BUBBLE_LOOK_MS)
        }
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
        val openedAt = opening.shown(UrlNormalizer.chatFromUrl(loadedUrl))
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
    private fun clearShownNotices(openedAt: Long?) {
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
