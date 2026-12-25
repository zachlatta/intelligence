package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.text.format.DateFormat
import android.view.View
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import java.time.Duration
import java.time.Instant
import java.time.ZoneId
import java.util.Date

/**
 * The bar above the Bots page: "Quiet for…" opens the choice of 1, 2 or 4 hours; while quiet time
 * runs it shows until when, with one tap to end it. What quiet means is [AlertCoordinator]'s.
 */
class QuietForBar(private val activity: AppCompatActivity) {
    private val bar: View = activity.findViewById(R.id.quiet_bar)
    private val text: TextView = activity.findViewById(R.id.quiet_text)
    private val end: Button = activity.findViewById(R.id.quiet_end)
    private val coordinator = AlertRuntime.coordinator(activity)
    private val refresh = Runnable { show() }

    private val clockChanges = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) = show()
    }

    init {
        bar.visibility = View.VISIBLE
        text.setOnClickListener { choose() }
        end.setOnClickListener { endNow() }
    }

    fun onResume() {
        val filter = IntentFilter(Intent.ACTION_TIME_CHANGED).apply { addAction(Intent.ACTION_TIMEZONE_CHANGED) }
        ContextCompat.registerReceiver(activity, clockChanges, filter, ContextCompat.RECEIVER_NOT_EXPORTED)
        show()
    }

    fun onPause() {
        activity.unregisterReceiver(clockChanges)
        bar.removeCallbacks(refresh)
    }

    private fun show() {
        bar.removeCallbacks(refresh)
        val until = coordinator.quietUntil()
        end.visibility = if (until == null) View.GONE else View.VISIBLE
        text.text = if (until == null) {
            activity.getString(R.string.quiet_for)
        } else {
            bar.postDelayed(refresh, Duration.between(Instant.now(), until).toMillis().coerceAtLeast(0) + 200)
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
        dialog.show()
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
            AlertDialog.Builder(activity).setMessage(message).setPositiveButton(android.R.string.ok, null).show()
        }
        show()
    }

    /** [at] in the phone's own time and its 12- or 24-hour form. */
    private fun clock(at: Instant): String = DateFormat.getTimeFormat(activity).format(Date.from(at))

    private companion object {
        /** What Android asks for of anything that is tapped. */
        const val MIN_TOUCH_DP = 48
    }
}
