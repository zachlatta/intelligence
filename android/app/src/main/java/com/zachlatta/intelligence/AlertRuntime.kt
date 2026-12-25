package com.zachlatta.intelligence

import android.app.AlarmManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.provider.Settings
import android.util.Log
import java.time.Instant
import java.time.ZoneId
import java.util.concurrent.ConcurrentHashMap

/**
 * Production Android wiring for [AlertCoordinator]: connects it to [PendingNoticeStore],
 * [ConversationNotifier], [AlarmManager], and [ActiveConversationTracker].
 */
object AlertRuntime {
    private const val TAG = "AlertRuntime"

    @Volatile
    private var instance: AlertCoordinator? = null

    fun coordinator(context: Context): AlertCoordinator {
        instance?.let { return it }
        synchronized(this) {
            instance?.let { return it }
            val appCtx = context.applicationContext
            ScreenWake.of(appCtx) // it follows the screen from the start
            val prefs = AppPrefs(appCtx)
            val kv = SharedPrefsKeyValueStore(appCtx)
            val store = PendingNoticeStore(kv)
            val notifier = ConversationNotifier(appCtx)
            val scheduler = AndroidAlarmScheduler(appCtx)
            val coord = AlertCoordinator(
                store = store,
                sink = notifier,
                scheduler = scheduler,
                nowProvider = { Instant.now() },
                zoneProvider = { ZoneId.systemDefault() },
                quietHoursProvider = { prefs.quietStartMinutes to prefs.quietEndMinutes },
                quietFor = QuietFor(
                    kv = kv,
                    uptimeMs = SystemClock::elapsedRealtime,
                    bootCount = { Settings.Global.getInt(appCtx.contentResolver, Settings.Global.BOOT_COUNT, 0) },
                ),
                isConversationVisible = { convId, url ->
                    val trimmed = convId.take(64)
                    val urlConv = UrlNormalizer.conversationIdFromUrl(url)
                    ActiveConversationTracker.registerBotAlias(trimmed, urlConv)
                    val ids = ActiveConversationTracker.aliasesFor(trimmed) + listOfNotNull(urlConv)
                    ActiveConversationTracker.isAnyConversationVisible(ids)
                },
            )
            scheduler.onLateBatchReady = { coord.flushLateBatch() }
            instance = coord
            return coord
        }
    }
}

class AndroidAlarmScheduler(private val context: Context) : AlarmScheduler {
    private val mainHandler = Handler(Looper.getMainLooper())
    private val silenceRunnables = ConcurrentHashMap<Int, Runnable>()
    private var lateBatchRunnable: Runnable? = null

    @Volatile
    var onLateBatchReady: (() -> Unit)? = null

    override fun scheduleMorningWake(triggerAt: Instant) {
        val am = context.getSystemService(AlarmManager::class.java) ?: return
        scheduleExact(am, triggerAt.toEpochMilli(), morningWakeIntent())
    }

    override fun cancelMorningWake() {
        val am = context.getSystemService(AlarmManager::class.java) ?: return
        am.cancel(morningWakeIntent())
    }

    override fun scheduleSilenceTimeout(notificationId: Int, triggerAt: Instant) {
        cancelSilenceTimeout(notificationId)
        val delayMs = (triggerAt.toEpochMilli() - System.currentTimeMillis()).coerceAtLeast(1_000L)
        // Schedule both an in-process timer (when awake) and an AlarmManager backup (when Dozing).
        val runnable = Runnable {
            silenceRunnables.remove(notificationId)
            AlertRuntime.coordinator(context).onSilenceTimeout(notificationId)
        }
        silenceRunnables[notificationId] = runnable
        mainHandler.postDelayed(runnable, delayMs)

        val am = context.getSystemService(AlarmManager::class.java) ?: return
        scheduleExact(am, triggerAt.toEpochMilli(), silenceTimeoutIntent(notificationId))
    }

    override fun cancelSilenceTimeout(notificationId: Int) {
        silenceRunnables.remove(notificationId)?.let { mainHandler.removeCallbacks(it) }
        val am = context.getSystemService(AlarmManager::class.java) ?: return
        am.cancel(silenceTimeoutIntent(notificationId))
    }

    override fun scheduleLateBatchFlush(delayMs: Long) {
        lateBatchRunnable?.let { mainHandler.removeCallbacks(it) }
        val r = Runnable {
            lateBatchRunnable = null
            onLateBatchReady?.invoke()
        }
        lateBatchRunnable = r
        mainHandler.postDelayed(r, delayMs)
    }

    /**
     * An exact alarm that also fires while the phone sleeps. Never setAlarmClock: that makes it the
     * phone's "next alarm", with an icon in the status bar, and a Do Not Disturb schedule that may end
     * at the next alarm would then end because of it.
     */
    private fun scheduleExact(am: AlarmManager, triggerMs: Long, pi: PendingIntent) {
        try {
            val canExact = Build.VERSION.SDK_INT < Build.VERSION_CODES.S || am.canScheduleExactAlarms()
            if (canExact) {
                am.setExactAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, triggerMs, pi)
                return
            }
        } catch (e: SecurityException) {
            Log.w(TAG, "Exact alarm refused; falling back to setAndAllowWhileIdle", e)
        }
        am.setAndAllowWhileIdle(AlarmManager.RTC_WAKEUP, triggerMs, pi)
    }

    private fun morningWakeIntent(): PendingIntent =
        PendingIntent.getBroadcast(
            context,
            REQ_MORNING_WAKE,
            Intent(context, UrgentAlarmReceiver::class.java).apply {
                action = UrgentAlarmReceiver.ACTION_MORNING_WAKE
            },
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

    private fun silenceTimeoutIntent(notificationId: Int): PendingIntent =
        PendingIntent.getBroadcast(
            context,
            REQ_SILENCE_BASE + (notificationId and 0x7fff),
            Intent(context, UrgentAlarmReceiver::class.java).apply {
                action = UrgentAlarmReceiver.ACTION_SILENCE_TIMEOUT
                putExtra(UrgentAlarmReceiver.EXTRA_NOTIFICATION_ID, notificationId)
            },
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

    companion object {
        private const val TAG = "AndroidAlarmScheduler"
        private const val REQ_MORNING_WAKE = 9101
        private const val REQ_SILENCE_BASE = 10_000
    }
}
