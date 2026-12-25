package com.zachlatta.intelligence

import android.app.KeyguardManager
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.PowerManager
import android.os.SystemClock
import java.time.Duration
import java.time.Instant

/**
 * Tells, for one window, whether a person brought the chat it shows to the front, and when. Only that
 * stops a sounding emergency: a page that loads, reloads or is rebuilt, a window that Android builds
 * anew, and a screen that turns on show the chat too, with nobody there.
 *
 * Android does not say why a window comes back. Where it can be anything but a person, the window
 * waits for the first touch in it ([touched]) and the alarm goes on until then.
 */
class ChatOpening(
    private val isBubble: Boolean,
    private val now: () -> Instant,
    /** Whether the screen is off or locked, or was a moment ago ([ScreenWake]). */
    private val screenWakes: () -> Boolean,
) {
    /** Whether a person left this window; kept for when Android drops it and builds it anew. */
    var leftByPerson = false
        private set

    private var isStopped = false
    private var lostTop = false

    /** When a person brought the window to the front; it opens the first chat the window then shows. */
    private var openedAt: Instant? = null

    /** When the window came to the front with no sign of a person: the first touch in it opens the chat. */
    private var cameBackAt: Instant? = null
    private var touchedAt: Instant? = null
    private var chat: String? = null

    /** A new window is a person's doing, one built anew is not unless [leftByPerson] says they were away. */
    fun created(recreated: Boolean, byConfiguration: Boolean = false, leftByPerson: Boolean = false) {
        when {
            !recreated || leftByPerson -> openedAt = now()
            !byConfiguration || screenWakes() -> cameBackAt = now()
        }
    }

    /** A notice, a shortcut or the app's icon was tapped. */
    fun newIntent() {
        openedAt = now()
        cameBackAt = null
    }

    fun leaving() {
        leftByPerson = true
    }

    fun paused() {
        cameBackAt = null
        lostTop = false
    }

    fun stopped(byConfiguration: Boolean = false) {
        isStopped = true
        touchedAt = null
        // Android calls closing a bubble no leaving; with the screen on, and no new window built, it is nothing else.
        if (isBubble && !byConfiguration && !screenWakes()) leftByPerson = true
    }

    fun resumed() {
        val away = isStopped
        val left = leftByPerson
        isStopped = false
        leftByPerson = false
        when {
            openedAt != null -> {}
            away && (left || (isBubble && !screenWakes())) -> openedAt = now()
            // Only paused, Android's own dialogs do that too, and some close by themselves.
            away || left -> cameBackAt = now()
        }
    }

    /** Another window is in use while this one stays resumed, as in the list of recent apps. */
    fun topLost() {
        lostTop = true
    }

    /** This window is in use again; reports whether that is a person coming back to it. */
    fun topRegained(): Boolean {
        val back = lostTop && !screenWakes()
        lostTop = false
        if (back) openedAt = now()
        return back
    }

    /** A touch or key in the window. The time it opened the chat already on screen, or null if it did not. */
    fun touched(): Instant? {
        touchedAt = now()
        return cameBackAt.also { cameBackAt = null }
    }

    /**
     * The window in front shows [shown] (null: a page that is no chat). The time a person brought it to
     * the front, or null when it was there already or came by itself.
     */
    fun shown(shown: String?): Instant? {
        val moved = shown != chat
        chat = shown
        val byWindow = openedAt
        val byTap = touchedAt?.takeIf { moved && Duration.between(it, now()) <= TAP_OPENS_WITHIN }
        openedAt = null
        // One tap goes to one page: a redirect right after it does not count.
        if (moved || byWindow != null) touchedAt = null
        return if (shown == null) null else byWindow ?: byTap
    }

    private companion object {
        val TAP_OPENS_WITHIN: Duration = Duration.ofSeconds(5)
    }
}

/**
 * Whether a window that comes to the front now does so because the screen turned on or was unlocked.
 * Android shows the window sometimes just before and sometimes just after it says so.
 */
class ScreenWake(private val uptimeMs: () -> Long) {
    private var isAway = false
    private var backAtMs: Long? = null

    @Synchronized
    fun wentOff() {
        isAway = true
    }

    @Synchronized
    fun cameOn(isLocked: Boolean) {
        if (!isLocked) unlocked()
    }

    @Synchronized
    fun unlocked() {
        isAway = false
        backAtMs = uptimeMs()
    }

    @Synchronized
    fun explainsNow(): Boolean = isAway || backAtMs?.let { uptimeMs() - it < SETTLES_WITHIN_MS } == true

    companion object {
        private const val SETTLES_WITHIN_MS = 1_500L

        @Volatile
        private var instance: ScreenWake? = null

        /** The app's one, which follows the phone's screen as long as the process lives. */
        fun of(context: Context): ScreenWake {
            instance?.let { return it }
            synchronized(this) {
                instance?.let { return it }
                val app = context.applicationContext
                return ScreenWake(SystemClock::uptimeMillis).also {
                    if (isOff(app) || isLocked(app)) it.wentOff()
                    app.registerReceiver(
                        ScreenReceiver(it),
                        IntentFilter(Intent.ACTION_SCREEN_OFF).apply {
                            addAction(Intent.ACTION_SCREEN_ON)
                            addAction(Intent.ACTION_USER_PRESENT)
                        },
                    )
                    instance = it
                }
            }
        }

        /** Called when a window pauses: Android may tell of the dark screen only after it wakes. */
        fun checkOff(context: Context) {
            if (isOff(context)) of(context).wentOff()
        }

        private fun isOff(context: Context): Boolean =
            context.getSystemService(PowerManager::class.java)?.isInteractive == false

        private fun isLocked(context: Context): Boolean =
            context.getSystemService(KeyguardManager::class.java)?.isKeyguardLocked == true
    }

    private class ScreenReceiver(private val wake: ScreenWake) : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            when (intent.action) {
                Intent.ACTION_SCREEN_OFF -> wake.wentOff()
                Intent.ACTION_SCREEN_ON -> wake.cameOn(isLocked(context))
                Intent.ACTION_USER_PRESENT -> wake.unlocked()
            }
        }
    }
}
