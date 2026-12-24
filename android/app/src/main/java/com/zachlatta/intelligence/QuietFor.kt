package com.zachlatta.intelligence

import java.time.Duration
import java.time.Instant
import kotlin.math.abs

/**
 * The quiet time the owner starts by hand ("Quiet for 2 hours"). It only holds when that time ends:
 * what quiet means and when notices sound again are [QuietWindow]'s and [AlertCoordinator]'s, as for
 * the night.
 *
 * The end is stored as a time of day and as the phone's uptime. Uptime cannot be set, so two hours
 * stay two hours when the clock is; the time of day is what is left after a restart, when the uptime
 * begins at zero again ([bootCount] tells).
 */
class QuietFor(
    private val kv: KeyValueStore,
    private val uptimeMs: () -> Long,
    private val bootCount: () -> Int,
) {
    @Synchronized
    fun start(now: Instant, duration: Duration) = store(now.toEpochMilli() + duration.toMillis(), duration.toMillis())

    @Synchronized
    fun end() = kv.putString(KEY, "")

    /** When the quiet time that runs at [now] ends, or null when none does. */
    @Synchronized
    fun until(now: Instant): Instant? {
        val parts = kv.getString(KEY).orEmpty().split(' ').mapNotNull { it.toLongOrNull() }
        if (parts.size != 3) return null
        val (storedMs, endUptimeMs, boot) = parts
        val nowMs = now.toEpochMilli()
        val untilMs = if (boot == bootCount().toLong()) {
            val byUptime = nowMs + endUptimeMs - uptimeMs()
            // Both clocks drift a little apart; only a clock that was set moves the end.
            if (abs(byUptime - storedMs) < CLOCK_SET_MS) storedMs else byUptime
        } else {
            minOf(storedMs, nowMs + MAX.toMillis())
        }
        if (nowMs >= untilMs) {
            end()
            return null
        }
        return Instant.ofEpochMilli(untilMs)
    }

    /** Stores the end anew, after a restart (a new uptime) or a set clock (a new time of day). */
    @Synchronized
    fun rebase(now: Instant) {
        val untilMs = until(now)?.toEpochMilli() ?: return
        store(untilMs, untilMs - now.toEpochMilli())
    }

    private fun store(untilMs: Long, leftMs: Long) =
        kv.putString(KEY, "$untilMs ${uptimeMs() + leftMs} ${bootCount()}")

    companion object {
        /** The choices the app offers. */
        val HOURS = listOf(1, 2, 4)
        private val MAX = Duration.ofHours(HOURS.max().toLong())
        private const val CLOCK_SET_MS = 5_000L
        private const val KEY = "quiet_for_v1"
    }
}
