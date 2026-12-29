package com.zachlatta.intelligence

import java.time.Instant
import java.time.LocalDate
import java.time.LocalTime
import java.time.ZoneId
import java.time.ZonedDateTime
import java.time.format.DateTimeFormatter
import java.util.Locale

/**
 * Notice alert levels, ordered lowest to highest.
 * Only [URGENT] and [EMERGENCY] may use alarm/urgent channels; [NORMAL] never can.
 */
enum class AlertLevel {
    NORMAL,
    URGENT,
    EMERGENCY,
}

/**
 * Pure time-window and alert-level rules for urgent/emergency notices.
 * Every function takes an explicit [Instant] and [ZoneId] so tests control the clock and zone.
 */
object QuietWindow {
    /** Default night window: 11:00 PM to 8:00 AM in the phone's current time zone. */
    const val DEFAULT_START_MINUTES = 23 * 60
    const val DEFAULT_END_MINUTES = 8 * 60

    /** How long an urgent or emergency alarm rings before silencing itself (within 20-30 s). */
    const val ALARM_DURATION_MS = 25_000L

    /** An urgent notice older than this on arrival is treated as late delivery (after offline). */
    const val LATE_DELIVERY_THRESHOLD_MS = 60_000L

    /** Short debounce window for grouping late urgent notices delivered together on reconnect. */
    const val LATE_BATCH_WINDOW_MS = 1_500L

    private val timeFormatter = DateTimeFormatter.ofPattern("HH:mm", Locale.US)

    /**
     * Maps an incoming event to its [AlertLevel].
     * Older-app compatibility: emergency events keep `urgency = "urgent"` and set
     * `alertLevel = "emergency"`. Any unknown urgency or alertLevel falls back to [AlertLevel.NORMAL].
     */
    fun classify(event: NotificationEvent): AlertLevel {
        if (event.alertLevel.equals("emergency", ignoreCase = true) ||
            event.urgency.equals("emergency", ignoreCase = true)
        ) {
            return AlertLevel.EMERGENCY
        }
        if (event.urgency.equals("urgent", ignoreCase = true)) {
            return AlertLevel.URGENT
        }
        return AlertLevel.NORMAL
    }

    /**
     * Reports whether [now] falls in the phone's quiet window `[startMinutes, endMinutes)` in [zone].
     * Edges: at `startMinutes` (e.g. 23:00) it IS quiet; at `endMinutes` (e.g. 08:00) it is NOT quiet.
     * Equal start and end disables quiet hours.
     */
    fun isQuiet(
        now: Instant,
        zone: ZoneId,
        startMinutes: Int = DEFAULT_START_MINUTES,
        endMinutes: Int = DEFAULT_END_MINUTES,
    ): Boolean {
        val start = normalizeMinutes(startMinutes)
        val end = normalizeMinutes(endMinutes)
        if (start == end) return false
        val local = now.atZone(zone).toLocalTime()
        val minuteOfDay = local.hour * 60 + local.minute
        return if (start > end) {
            // Wraps midnight, e.g. 23:00 -> 08:00
            minuteOfDay >= start || minuteOfDay < end
        } else {
            // Same-day window, e.g. 01:00 -> 07:00
            minuteOfDay >= start && minuteOfDay < end
        }
    }

    /**
     * Computes the exact next instant when wall-clock time reaches [endMinutes] in [zone],
     * strictly after [now]. Handles spring-forward and fall-back daylight saving transitions via
     * [ZonedDateTime.of].
     */
    fun nextQuietEnd(
        now: Instant,
        zone: ZoneId,
        endMinutes: Int = DEFAULT_END_MINUTES,
    ): Instant {
        val end = normalizeMinutes(endMinutes)
        val endTime = LocalTime.of(end / 60, end % 60)
        val zdt = now.atZone(zone)
        val today = ZonedDateTime.of(zdt.toLocalDate(), endTime, zone)
        if (today.toInstant().isAfter(now)) {
            return today.toInstant()
        }
        return ZonedDateTime.of(zdt.toLocalDate().plusDays(1), endTime, zone).toInstant()
    }

    /**
     * When the night that [now] is in ([isQuiet]) began: the last [startMinutes] in [zone], not after
     * [now]. A start that the clock skips is when it skips, and of one that comes twice the first counts.
     */
    fun quietStart(now: Instant, zone: ZoneId, startMinutes: Int = DEFAULT_START_MINUTES): Instant {
        val start = normalizeMinutes(startMinutes)
        val today = now.atZone(zone).toLocalDate()
        fun on(date: LocalDate): Instant {
            val local = date.atTime(start / 60, start % 60)
            val skipped = zone.rules.getTransition(local)?.takeIf { it.isGap }
            return skipped?.instant ?: local.atZone(zone).toInstant()
        }
        return on(today).takeUnless { it.isAfter(now) } ?: on(today.minusDays(1))
    }

    /**
     * When notices sound again: the end of the quiet time the owner started ([quietForUntil], null when
     * none runs) or, if that end or [now] is in the night, the end of the night. Null when it is not
     * quiet at [now].
     */
    fun soundsAgainAt(
        now: Instant,
        zone: ZoneId,
        startMinutes: Int,
        endMinutes: Int,
        quietForUntil: Instant?,
    ): Instant? {
        val from = quietForUntil ?: now
        return if (isQuiet(from, zone, startMinutes, endMinutes)) nextQuietEnd(from, zone, endMinutes) else quietForUntil
    }

    fun normalizeMinutes(minutes: Int): Int {
        val mod = minutes % (24 * 60)
        return if (mod < 0) mod + 24 * 60 else mod
    }

    /** Parses "HH:MM" (00:00..23:59) into minutes since midnight, or null if invalid. */
    fun parseHHMM(raw: String?): Int? {
        val s = raw?.trim().orEmpty()
        val parts = s.split(':')
        if (parts.size != 2) return null
        val h = parts[0].toIntOrNull() ?: return null
        val m = parts[1].toIntOrNull() ?: return null
        if (h !in 0..23 || m !in 0..59) return null
        return h * 60 + m
    }

    fun formatHHMM(minutes: Int): String {
        val norm = normalizeMinutes(minutes)
        return String.format(Locale.US, "%02d:%02d", norm / 60, norm % 60)
    }

    fun formatSentTime(epochMs: Long, zone: ZoneId): String {
        if (epochMs <= 0L) return ""
        return Instant.ofEpochMilli(epochMs).atZone(zone).toLocalTime().format(timeFormatter)
    }
}
