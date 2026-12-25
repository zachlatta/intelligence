package com.zachlatta.intelligence

import android.app.NotificationManager
import android.app.Service
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.os.SystemClock
import android.util.Log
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
    private var foregroundStarted = false
    private var timeReceiverRegistered = false

    private lateinit var prefs: AppPrefs
    private lateinit var notifier: ConversationNotifier
    private lateinit var serviceNotice: ServiceNotice

    private val timeChangeReceiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            if (intent.action == Intent.ACTION_TIMEZONE_CHANGED || intent.action == Intent.ACTION_TIME_CHANGED) {
                AlertRuntime.coordinator(context).onTimezoneOrSettingsChanged()
            }
        }
    }

    private val httpClient: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .connectTimeout(15, TimeUnit.SECONDS)
            // The server sends an SSE keepalive every 15 seconds; a silent minute means a dead
            // (half-open) connection, so time out and reconnect instead of waiting forever.
            .readTimeout(60, TimeUnit.SECONDS)
            .build()
    }

    companion object {
        private const val TAG = "NotificationStreamSvc"
        const val ACTION_RECONNECT = "${BuildConfig.APPLICATION_ID}.ACTION_RECONNECT"

        private val connectingStatus: String
            get() = if (BuildConfig.BOTS_ONLY) "Connecting to Bots…" else "Connecting to Intelligence…"

        private val connectedStatus: String
            get() = if (BuildConfig.BOTS_ONLY) "Connected to Bots" else "Connected"

        private const val OFFLINE_STATUS = "Offline: notices come once it reconnects"

        /**
         * Runs [startForeground] and catches Android's start refusals ([SecurityException] and
         * [IllegalStateException], including ForegroundServiceStartNotAllowedException) so
         * [onCreate] logs and stops cleanly instead of crashing.
         */
        fun startForegroundSafe(
            startForeground: () -> Unit,
            onRefused: (Throwable) -> Unit,
        ): Boolean {
            return try {
                startForeground()
                true
            } catch (e: SecurityException) {
                onRefused(e)
                false
            } catch (e: IllegalStateException) {
                onRefused(e)
                false
            }
        }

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
        notifier.pruneLegacyShortcuts()
        serviceNotice = ServiceNotice(
            initial = connectingStatus,
            connected = connectedStatus,
            offline = OFFLINE_STATUS,
            uptimeMs = SystemClock::elapsedRealtime,
            post = ::postServiceNotification,
        )
        val fgsType = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING
        } else {
            0
        }
        foregroundStarted = startForegroundSafe(
            startForeground = {
                ServiceCompat.startForeground(
                    this,
                    ConversationNotifier.SERVICE_NOTIFICATION_ID,
                    notifier.buildServiceNotification(connectingStatus),
                    fgsType,
                )
            },
            onRefused = { e ->
                Log.w(TAG, "Foreground service start refused in onCreate; stopping cleanly", e)
                stopSelf()
            },
        )
        if (!foregroundStarted) return

        val filter = IntentFilter().apply {
            addAction(Intent.ACTION_TIMEZONE_CHANGED)
            addAction(Intent.ACTION_TIME_CHANGED)
        }
        ContextCompat.registerReceiver(this, timeChangeReceiver, filter, ContextCompat.RECEIVER_NOT_EXPORTED)
        timeReceiverRegistered = true
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        stopSelf()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (!foregroundStarted) {
            stopSelf(startId)
            return START_NOT_STICKY
        }
        if (intent?.action == ACTION_RECONNECT || streamJob == null || streamJob?.isActive != true) {
            restartStream()
        }
        return START_STICKY
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onDestroy() {
        if (timeReceiverRegistered) {
            try {
                unregisterReceiver(timeChangeReceiver)
            } catch (_: IllegalArgumentException) {
            }
            timeReceiverRegistered = false
        }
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
        val coordinator = AlertRuntime.coordinator(this)
        while (scope.isActive) {
            val serverUrl = prefs.serverUrl.trimEnd('/')
            if (serverUrl.isBlank()) {
                needsOwner("Set server URL in Settings")
                delay(10_000L)
                continue
            }

            val cookieHeader = CookieManager.getInstance().getCookie(serverUrl).orEmpty()
            if (!cookieHeader.contains("intelligence_session=")) {
                needsOwner("Sign in to enable notifications")
                delay(5_000L)
                continue
            }

            val clientId = prefs.getOrCreateClientId()
            val deviceName = "${Build.MANUFACTURER} ${Build.MODEL}".trim()
            val suppress = prefs.suppressPhoneWebPush
            val wantUnreadReplay = prefs.needsUnreadReplay || prefs.lastAppVersionCode < BuildConfig.VERSION_CODE
            val streamUrl = buildString {
                append(serverUrl)
                append("/api/notifications/stream?clientId=")
                append(URLEncoder.encode(clientId, "UTF-8"))
                append("&deviceName=")
                append(URLEncoder.encode(deviceName, "UTF-8"))
                append("&platform=android&suppressPhoneWebPush=")
                append(suppress)
                if (wantUnreadReplay) {
                    append("&replayUnread=true")
                }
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

            reconnecting(if (BuildConfig.BOTS_ONLY) connectingStatus else "Connecting…")
            var unauthorized = false
            try {
                val call = httpClient.newCall(reqBuilder.build())
                activeCall = call
                call.execute().use { resp ->
                    when {
                        resp.code == 401 -> {
                            unauthorized = true
                            needsOwner("Signed out — open app to sign in")
                        }
                        !resp.isSuccessful -> {
                            reconnecting("Stream error (HTTP ${resp.code}), retrying…")
                        }
                        else -> {
                            backoffMs = 2_000L
                            ActiveConversationTracker.updateStreamStatus(connectedStatus)
                            serviceNotice.onConnected()
                            val body = resp.body ?: return@use
                            val source = body.source()
                            val parser = SseParser()
                            while (scope.isActive && !source.exhausted()) {
                                val line = source.readUtf8Line() ?: break
                                val frame = parser.feedLine(line) ?: continue
                                if (frame.id.isNotBlank() && (frame.event == "notification" || frame.event == "connected")) {
                                    prefs.lastEventId = frame.id
                                }
                                when (frame.event) {
                                    "notification" -> {
                                        val ev = SseParser.parseNotificationEvent(frame.data)
                                        if (ev != null && NotificationFilter.shouldNotify(BuildConfig.BOTS_ONLY, ev)) {
                                            coordinator.onNotificationEvent(ev)
                                        }
                                    }
                                    "conversation_read", "card_closed" -> {
                                        val readEv = SseParser.parseConversationReadEvent(frame.data)
                                        if (readEv != null) {
                                            if (frame.event == "card_closed") {
                                                coordinator.onCardClosed(readEv.conversationId, readEv.eventIds)
                                            } else {
                                                coordinator.onConversationReadElsewhere(readEv.conversationId, readEv.eventIds)
                                            }
                                        }
                                    }
                                    "unread_replay" -> {
                                        val ev = SseParser.parseNotificationEvent(frame.data)
                                        if (ev != null && NotificationFilter.shouldNotify(BuildConfig.BOTS_ONLY, ev)) {
                                            coordinator.onUnreadReplayEvent(ev)
                                        }
                                    }
                                    "unread_replay_done" -> {
                                        prefs.needsUnreadReplay = false
                                        prefs.lastAppVersionCode = BuildConfig.VERSION_CODE
                                    }
                                }
                            }
                        }
                    }
                }
            } catch (e: Exception) {
                if (!scope.isActive) return
                reconnecting("Reconnecting (${e.javaClass.simpleName})…")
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

    /** [status] shows in Settings; the notification says so only once it lasts. */
    private fun reconnecting(status: String) {
        ActiveConversationTracker.updateStreamStatus(status)
        serviceNotice.onReconnecting()
    }

    private fun needsOwner(status: String) {
        ActiveConversationTracker.updateStreamStatus(status)
        serviceNotice.onOwnerNeeded(status)
    }

    private fun postServiceNotification(status: String) {
        val nm = getSystemService(NotificationManager::class.java)
        nm?.notify(
            ConversationNotifier.SERVICE_NOTIFICATION_ID,
            notifier.buildServiceNotification(status),
        )
    }
}
