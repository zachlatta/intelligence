package com.zachlatta.intelligence

import android.content.Context
import android.media.AudioAttributes
import android.media.AudioManager
import android.media.Ringtone
import android.media.RingtoneManager
import android.os.Build
import android.os.SystemClock
import android.os.VibrationAttributes
import android.os.VibrationEffect
import android.os.Vibrator
import android.os.VibratorManager

/**
 * Which notices are sounding. There is one alarm for all of them: it starts with the first and stops
 * when the last is opened, swiped away or timed out.
 */
class RingingNotices(
    private val start: () -> Unit,
    private val stop: () -> Unit,
    private val uptimeMs: () -> Long = SystemClock::uptimeMillis,
) {
    private val sinceMs = mutableMapOf<Int, Long>()

    @Synchronized
    fun add(notificationId: Int) {
        if (sinceMs.isEmpty()) start()
        sinceMs[notificationId] = uptimeMs() // once it can be heard
    }

    @Synchronized
    fun remove(notificationId: Int) {
        if (sinceMs.remove(notificationId) != null && sinceMs.isEmpty()) stop()
    }

    /** Since when [notificationId] sounds (its latest notice), by the phone's uptime, or null when it does not. */
    @Synchronized
    fun since(notificationId: Int): Long? = sinceMs[notificationId]

    val isAny: Boolean @Synchronized get() = sinceMs.isNotEmpty()
}

/**
 * Plays the phone's alarm tone and vibrates, as an alarm, for the notices that sound.
 *
 * The app does this itself and the notification channels have no sound, because Android drops a
 * notification's sound in cases an alarm must survive: it groups an app's notices once a few wait and
 * mutes those that join, and with the ringer on silent it leaves out the vibration. As an alarm
 * (USAGE_ALARM) both still follow the alarm volume, and Do Not Disturb when that blocks alarms.
 */
object AlarmRinger {
    private const val IN_CALL_VOLUME = 0.125f
    private val VIBRATION_PATTERN = longArrayOf(0, 800, 400, 800, 400)

    private var ringtone: Ringtone? = null
    private var appContext: Context? = null
    private val ringing = RingingNotices(::play, ::silence)

    fun start(context: Context, notificationId: Int) {
        appContext = context.applicationContext
        ringing.add(notificationId)
    }

    fun stop(notificationId: Int) = ringing.remove(notificationId)

    fun soundingSince(notificationId: Int): Long? = ringing.since(notificationId)

    val isSounding: Boolean get() = ringing.isAny

    private fun play() {
        val context = appContext ?: return
        val uri = RingtoneManager.getActualDefaultRingtoneUri(context, RingtoneManager.TYPE_ALARM)
            ?: RingtoneManager.getDefaultUri(RingtoneManager.TYPE_ALARM)
            ?: RingtoneManager.getDefaultUri(RingtoneManager.TYPE_NOTIFICATION)
        val inCall = context.getSystemService(AudioManager::class.java)?.mode != AudioManager.MODE_NORMAL
        ringtone = RingtoneManager.getRingtone(context, uri)?.apply {
            audioAttributes = AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_ALARM)
                .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION)
                .build()
            isLooping = true
            volume = if (inCall) IN_CALL_VOLUME else 1f
            play()
        }
        val effect = VibrationEffect.createWaveform(VIBRATION_PATTERN, 0)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            vibrator(context)?.vibrate(effect, VibrationAttributes.createForUsage(VibrationAttributes.USAGE_ALARM))
        } else {
            @Suppress("DEPRECATION")
            vibrator(context)?.vibrate(effect, AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_ALARM).build())
        }
    }

    private fun silence() {
        ringtone?.stop()
        ringtone = null
        appContext?.let { vibrator(it)?.cancel() }
    }

    private fun vibrator(context: Context): Vibrator? =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            context.getSystemService(VibratorManager::class.java)?.defaultVibrator
        } else {
            @Suppress("DEPRECATION")
            context.getSystemService(Vibrator::class.java)
        }
}
