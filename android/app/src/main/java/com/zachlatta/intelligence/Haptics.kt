package com.zachlatta.intelligence

import android.annotation.SuppressLint
import android.os.Build
import android.util.Log
import android.view.HapticFeedbackConstants
import android.view.View

/**
 * Semantic tactile cues the web page can request over the [WebViewConfigurator] message bridge.
 * Only these exact wire names are accepted; everything else is ignored.
 */
enum class HapticCue(val wireName: String) {
    /** Light tactile tick: manual send, opening/switching a chat, toggle, dictation start/stop. */
    TICK("tick"),

    /** Server accepted an approval or other decision. */
    CONFIRM("confirm"),

    /** Send failed, or a decision was refused or failed. */
    REJECT("reject"),

    /** Long-press menu activation. */
    LONG_PRESS("long_press"),
    ;

    companion object {
        private val byWireName = entries.associateBy { it.wireName }

        /** Parses an exact cue name from the fixed list, or returns null for anything else. */
        fun fromWireName(raw: String?): HapticCue? = if (raw == null) null else byWireName[raw]
    }
}

/**
 * Maps [HapticCue]s to [HapticFeedbackConstants] for a given API level, falling back to
 * constants available on older releases (minSdk 30) while using richer Android 14+ cues when present.
 */
object HapticConstants {
    @SuppressLint("InlinedApi") // Every newer constant is guarded by an explicit sdkInt check.
    fun forCue(cue: HapticCue, sdkInt: Int): Int = when (cue) {
        HapticCue.TICK ->
            if (sdkInt >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) HapticFeedbackConstants.SEGMENT_TICK
            else HapticFeedbackConstants.CLOCK_TICK
        HapticCue.CONFIRM ->
            if (sdkInt >= Build.VERSION_CODES.R) HapticFeedbackConstants.CONFIRM
            else HapticFeedbackConstants.VIRTUAL_KEY
        HapticCue.REJECT ->
            if (sdkInt >= Build.VERSION_CODES.R) HapticFeedbackConstants.REJECT
            else HapticFeedbackConstants.LONG_PRESS
        HapticCue.LONG_PRESS ->
            HapticFeedbackConstants.LONG_PRESS
    }
}

/** Plays tactile cues. Kept as a functional interface so unit tests can record calls without a View. */
fun interface HapticPlayer {
    fun perform(cue: HapticCue): Boolean
}

/**
 * Plays cues through a platform callback, normally [View.performHapticFeedback]. That path
 * honours the system "Touch feedback" setting (`haptic_feedback_enabled`) and needs no VIBRATE
 * permission.
 */
class PlatformHapticPlayer(
    private val sdkInt: Int,
    private val performConstant: (Int) -> Boolean,
) : HapticPlayer {
    override fun perform(cue: HapticCue): Boolean =
        runCatching { performConstant(HapticConstants.forCue(cue, sdkInt)) }.getOrDefault(false)
}

/**
 * Pure bridge logic behind the `IntelligenceHaptics` WebMessageListener, kept free of Android View
 * dependencies so origin, frame, and cue validation run directly in JVM unit tests.
 */
object Haptics {
    const val LISTENER_NAME = "IntelligenceHaptics"
    private const val LOG_TAG = "IntelligenceHaptics"

    /**
     * Validates a message from the WebView and plays the requested cue when it comes from the
     * configured server's own origin in the main frame and names a known [HapticCue].
     * Returns true when a valid cue was dispatched to [player], false when ignored.
     */
    fun handleMessage(
        serverUrl: String,
        sourceOrigin: String?,
        isMainFrame: Boolean,
        raw: String?,
        player: HapticPlayer,
    ): Boolean {
        if (!isMainFrame) return false
        if (!UrlNormalizer.isSameOrigin(serverUrl, sourceOrigin)) return false
        val cue = HapticCue.fromWireName(raw) ?: return false
        player.perform(cue)
        return true
    }

    /**
     * A [HapticPlayer] backed by [view]; respects both the system touch-feedback setting and
     * `view.isHapticFeedbackEnabled` (no ignore flags).
     */
    fun viewPlayer(view: View): HapticPlayer =
        PlatformHapticPlayer(Build.VERSION.SDK_INT) { constant ->
            val performed = view.performHapticFeedback(constant)
            Log.d(LOG_TAG, "performHapticFeedback constant=$constant performed=$performed")
            performed
        }
}
