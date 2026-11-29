package com.zachlatta.intelligence

import android.content.Intent
import android.os.Bundle
import android.webkit.WebView
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import java.util.UUID

/**
 * Resizeable, embeddable activity hosted inside an Android Bubble.
 * Each Grimm chat (/grimm/<id>) or workflow ask (/workflow-runs/<id>) opens in its own BubbleActivity
 * instance with full microphone dictation support.
 */
class BubbleActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var webView: WebView
    private lateinit var configurator: WebViewConfigurator

    private val activityKey = "bubble-" + UUID.randomUUID().toString()
    private var conversationId: String? = null

    companion object {
        const val EXTRA_TARGET_URL = "target_url"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
        const val EXTRA_TITLE = "title"
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        SystemInsets.edgeToEdge(this)
        setContentView(R.layout.activity_bubble)
        SystemInsets.apply(findViewById(R.id.bubble_root))

        prefs = AppPrefs(this)
        webView = findViewById(R.id.bubble_webview)

        configurator = WebViewConfigurator(
            activity = this,
            serverUrlProvider = { prefs.serverUrl },
            onUrlChanged = { url ->
                val detected = UrlNormalizer.conversationIdFromUrl(url)
                if (!detected.isNullOrBlank()) {
                    conversationId = detected
                    ActiveConversationTracker.setVisible(activityKey, conversationId)
                }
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

        loadFromIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        loadFromIntent(intent)
    }

    override fun onResume() {
        super.onResume()
        ActiveConversationTracker.setVisible(activityKey, conversationId)
    }

    override fun onPause() {
        ActiveConversationTracker.clearVisible(activityKey)
        super.onPause()
    }

    override fun onDestroy() {
        ActiveConversationTracker.clearVisible(activityKey)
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

    private fun loadFromIntent(intent: Intent?) {
        conversationId = intent?.getStringExtra(EXTRA_CONVERSATION_ID)
        val server = prefs.serverUrl
        if (server.isBlank()) return
        val safeTarget = UrlNormalizer.validatedTargetUrl(server, intent?.getStringExtra(EXTRA_TARGET_URL))
        val urlToLoad = safeTarget ?: server
        if (conversationId.isNullOrBlank()) {
            conversationId = UrlNormalizer.conversationIdFromUrl(urlToLoad)
        }
        ActiveConversationTracker.setVisible(activityKey, conversationId)
        configurator.loadUrl(urlToLoad)
    }
}
