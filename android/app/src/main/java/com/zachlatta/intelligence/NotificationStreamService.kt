package com.zachlatta.intelligence

import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.webkit.CookieManager
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import okhttp3.Call
import okhttp3.OkHttpClient
import okhttp3.Request
import java.net.URLEncoder
import java.util.concurrent.TimeUnit

/**
 * Decides which SSE notification events should be shown by the current app flavor.
 */
object NotificationFilter {
    private val botsFlavorKinds = setOf(
        "bot_alert",
        "bot_reply",
        "bot_routine_paused",
        "workflow_ask",
        "workflow_failed",
    )

    fun shouldNotify(botsOnly: Boolean, event: NotificationEvent): Boolean {
        if (!botsOnly) return true
        if (event.kind in botsFlavorKinds) return true
        val url = event.url.trim()
        return url == "/bots" ||
            url.startsWith("/bots/") ||
            url.startsWith("/bots?") ||
            url.startsWith("/bots#")
    }
}

/**
 * Foreground service maintaining a persistent authenticated SSE connection to
 * GET /api/notifications/stream on the configured Intelligence server.
 *
 * Uses the session cookie from Android WebView's CookieManager so signing in once in the app
 * authenticates both the WebView and the background notification stream with no extra token setup.
 */
class NotificationStreamService : Service() {

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private var streamJob: Job? = null
    @Volatile
    private var activeCall: Call? = null

    private lateinit var prefs: AppPrefs
    private lateinit var notifier: ConversationNotifier

    private val httpClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(15, TimeUnit.SECONDS)
            // The server sends an SSE keepalive every 15 seconds; a silent minute means a dead
            // (half-open) connection, so time out and reconnect instead of waiting forever.
            .readTimeout(60, TimeUnit.SECONDS)
            .build()
    }

    companion object {
        const val ACTION_RECONNECT = "${BuildConfig.APPLICATION_ID}.ACTION_RECONNECT"

        private val connectingStatus: String
            get() = if (BuildConfig.BOTS_ONLY) "Connecting to Bots…" else "Connecting to Intelligence…"

        private val connectedStatus: String
            get() = if (BuildConfig.BOTS_ONLY) "Connected to Bots" else "Connected"

        fun start(context: Context, forceReconnect: Boolean = false) {
            val prefs = AppPrefs(context)
            if (prefs.serverUrl.isBlank()) return
            val intent = Intent(context, NotificationStreamService::class.java).apply {
                if (forceReconnect) action = ACTION_RECONNECT
            }
            ContextCompat.startForegroundService(context, intent)
        }

        fun stop(context: Context) {
            context.stopService(Intent(context, NotificationStreamService::class.java))
        }
    }

    override fun onCreate() {
        super.onCreate()
        prefs = AppPrefs(this)
        notifier = ConversationNotifier(this)
        notifier.ensureChannels()
        val fgsType = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING
        } else {
            0
        }
        ServiceCompat.startForeground(
            this,
            ConversationNotifier.SERVICE_NOTIFICATION_ID,
            notifier.buildServiceNotification(connectingStatus),
            fgsType,
        )
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        stopSelf()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_RECONNECT || streamJob == null || streamJob?.isActive != true) {
            restartStream()
        }
        return START_STICKY
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onDestroy() {
        activeCall?.cancel()
        streamJob?.cancel()
        scope.cancel()
        ActiveConversationTracker.updateStreamStatus("Disconnected")
        super.onDestroy()
    }

    private fun restartStream() {
        activeCall?.cancel()
        streamJob?.cancel()
        streamJob = scope.launch { runLoop() }
    }

    private suspend fun runLoop() {
        var backoffMs = 2_000L
        while (scope.isActive) {
            val serverUrl = prefs.serverUrl.trimEnd('/')
            if (serverUrl.isBlank()) {
                updateStatus("Set server URL in Settings")
                delay(10_000L)
                continue
            }

            val cookieHeader = CookieManager.getInstance().getCookie(serverUrl).orEmpty()
            if (!cookieHeader.contains("intelligence_session=")) {
                updateStatus("Sign in to enable notifications")
                delay(5_000L)
                continue
            }

            val clientId = prefs.getOrCreateClientId()
            val deviceName = "${Build.MANUFACTURER} ${Build.MODEL}".trim()
            val suppress = prefs.suppressPhoneWebPush
            val streamUrl = buildString {
                append(serverUrl)
                append("/api/notifications/stream?clientId=")
                append(URLEncoder.encode(clientId, "UTF-8"))
                append("&deviceName=")
                append(URLEncoder.encode(deviceName, "UTF-8"))
                append("&platform=android&suppressPhoneWebPush=")
                append(suppress)
            }

            val reqBuilder = Request.Builder()
                .url(streamUrl)
                .header("Accept", "text/event-stream")
                .header("Cache-Control", "no-cache")
                .header("Cookie", cookieHeader)

            val lastId = prefs.lastEventId
            if (lastId.isNotBlank()) {
                reqBuilder.header("Last-Event-ID", lastId)
            }

            updateStatus(if (BuildConfig.BOTS_ONLY) connectingStatus else "Connecting…")
            var unauthorized = false
            try {
                val call = httpClient.newCall(reqBuilder.build())
                activeCall = call
                call.execute().use { resp ->
                    when {
                        resp.code == 401 -> {
                            unauthorized = true
                            updateStatus("Signed out — open app to sign in")
                        }
                        !resp.isSuccessful -> {
                            updateStatus("Stream error (HTTP ${resp.code}), retrying…")
                        }
                        else -> {
                            backoffMs = 2_000L
                            updateStatus(connectedStatus)
                            val body = resp.body ?: return@use
                            val source = body.source()
                            val parser = SseParser()
                            while (scope.isActive && !source.exhausted()) {
                                val line = source.readUtf8Line() ?: break
                                val frame = parser.feedLine(line) ?: continue
                                if (frame.id.isNotBlank()) {
                                    prefs.lastEventId = frame.id
                                }
                                if (frame.event == "notification") {
                                    val ev = SseParser.parseNotificationEvent(frame.data)
                                    if (ev != null && NotificationFilter.shouldNotify(BuildConfig.BOTS_ONLY, ev)) {
                                        notifier.showConversationNotification(serverUrl, ev)
                                    }
                                }
                            }
                        }
                    }
                }
            } catch (e: Exception) {
                if (!scope.isActive) return
                updateStatus("Reconnecting (${e.javaClass.simpleName})…")
            } finally {
                activeCall = null
            }

            if (unauthorized) {
                delay(30_000L)
            } else {
                delay(backoffMs)
                backoffMs = (backoffMs * 2).coerceAtMost(30_000L)
            }
        }
    }

    private fun updateStatus(status: String) {
        ActiveConversationTracker.updateStreamStatus(status)
        val nm = getSystemService(NotificationManager::class.java)
        nm?.notify(
            ConversationNotifier.SERVICE_NOTIFICATION_ID,
            notifier.buildServiceNotification(status),
        )
    }
}
