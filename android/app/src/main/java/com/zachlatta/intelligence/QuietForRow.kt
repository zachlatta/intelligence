package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.Bundle
import android.text.format.DateFormat
import android.view.View
import android.view.ViewStub
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.core.content.ContextCompat
import java.time.Duration
import java.time.Instant
import java.time.ZoneId
import java.util.Date

/**
 * In Bots Settings, "Quiet for…" opens the choice of 1, 2 or 4 hours; while quiet time
 * runs it shows until when, with one tap to end it. What quiet means is [AlertCoordinator]'s.
 */
class QuietForRow(private val activity: SettingsActivity, savedState: Bundle?) {
    private val row = activity.findViewById<ViewStub>(R.id.quiet_for_stub).inflate()
    private val text: TextView = row.findViewById(R.id.quiet_text)
    private val end: Button = row.findViewById(R.id.quiet_end)
    private val coordinator = AlertRuntime.coordinator(activity)
    private val refresh = Runnable { show() }
    private var activeDialog: AlertDialog? = null
    private var endMessage: String? = null

    private val clockChanges = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) = show()
    }

    init {
        text.setOnClickListener { choose() }
        end.setOnClickListener { endNow() }
        if (savedState?.getBoolean(STATE_CHOOSING) == true) choose()
        savedState?.getString(STATE_END_MESSAGE)?.let(::showEndMessage)
    }

    fun onSaveInstanceState(outState: Bundle) {
        if (activeDialog?.isShowing != true) return
        // Ending quiet time changes which notices are waiting. Restore the original words.
        val message = endMessage
        if (message == null) outState.putBoolean(STATE_CHOOSING, true)
        else outState.putString(STATE_END_MESSAGE, message)
    }

    fun onDestroy() {
        activeDialog?.dismiss()
    }

    private fun showDialog(dialog: AlertDialog, message: String? = null) {
        activeDialog?.dismiss()
        activeDialog = dialog
        endMessage = message
        dialog.setOnDismissListener {
            if (activeDialog === dialog) {
                activeDialog = null
                endMessage = null
            }
        }
        dialog.show()
    }

    fun onResume() {
        val filter = IntentFilter(Intent.ACTION_TIME_CHANGED).apply { addAction(Intent.ACTION_TIMEZONE_CHANGED) }
        ContextCompat.registerReceiver(activity, clockChanges, filter, ContextCompat.RECEIVER_NOT_EXPORTED)
        show()
    }

    fun onPause() {
        activity.unregisterReceiver(clockChanges)
        row.removeCallbacks(refresh)
    }

    private fun show() {
        row.removeCallbacks(refresh)
        val until = coordinator.quietUntil()
        end.visibility = if (until == null) View.GONE else View.VISIBLE
        text.text = if (until == null) {
            activity.getString(R.string.quiet_for)
        } else {
            row.postDelayed(refresh, Duration.between(Instant.now(), until).toMillis().coerceAtLeast(0) + 200)
            activity.getString(R.string.quiet_for_on, clock(until))
        }
    }

    private fun choose() {
        val now = Instant.now()
        val prefs = AppPrefs(activity)
        val nightEnds = QuietWindow.nextQuietEnd(now, ZoneId.systemDefault(), prefs.quietEndMinutes)
        val choices = LinearLayout(activity).apply {
            orientation = LinearLayout.VERTICAL
            val pad = (16 * resources.displayMetrics.density).toInt()
            setPadding(pad, pad / 2, pad, 0)
        }
        // In one scrolling view with the choices: at a large text size Android squeezes the two apart.
        choices.addView(
            TextView(activity).apply {
                text = activity.getString(R.string.quiet_for_explained, clock(nightEnds))
                setTextAppearance(androidx.appcompat.R.style.TextAppearance_AppCompat_Subhead)
                val side = (8 * resources.displayMetrics.density).toInt()
                setPadding(side, 0, side, side)
            },
        )
        val dialog = AlertDialog.Builder(activity)
            .setTitle(R.string.quiet_for_title)
            .setView(ScrollView(activity).apply { addView(choices) })
            .setNegativeButton(android.R.string.cancel, null)
            .create()
        for (hours in QuietFor.HOURS) {
            val button = Button(activity).apply {
                isAllCaps = false
                minimumHeight = (MIN_TOUCH_DP * resources.displayMetrics.density).toInt()
                val until = clock(now.plus(Duration.ofHours(hours.toLong())))
                text = resources.getQuantityString(R.plurals.quiet_for_choice, hours, hours, until)
                setOnClickListener {
                    dialog.dismiss()
                    coordinator.startQuietFor(hours)
                    show()
                }
            }
            choices.addView(button)
        }
        showDialog(dialog)
    }

    private fun endNow() {
        val ended = coordinator.endQuietForEarly()
        val n = ended.unreadUrgent
        val message = when {
            n == 0 -> null
            ended.soundsAt == null -> activity.resources.getQuantityString(R.plurals.quiet_for_ended_unread, n, n)
            else -> activity.resources.getQuantityString(R.plurals.quiet_for_ended_night, n, n, clock(ended.soundsAt))
        }
        if (message == null) {
            Toast.makeText(activity, R.string.quiet_for_ended, Toast.LENGTH_LONG).show()
        } else {
            // Android cuts a toast after two lines, and this must be read to its end.
            showEndMessage(message)
        }
        show()
    }

    private fun showEndMessage(message: String) {
        val dialog = AlertDialog.Builder(activity).setMessage(message).setPositiveButton(android.R.string.ok, null).create()
        showDialog(dialog, message)
    }

    /** [at] in the phone's own time and its 12- or 24-hour form. */
    private fun clock(at: Instant): String = DateFormat.getTimeFormat(activity).format(Date.from(at))

    private companion object {
        const val STATE_CHOOSING = "quiet_for_choosing"
        const val STATE_END_MESSAGE = "quiet_for_end_message"

        /** What Android asks for of anything that is tapped. */
        const val MIN_TOUCH_DP = 48
    }
}
