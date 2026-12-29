package com.zachlatta.intelligence

import java.time.Duration
import java.time.Instant
import kotlin.math.abs

/**
 * The quiet time the owner starts by hand ("Quiet for 2 hours"). It only holds when that time began and ends:
 * what quiet means and when notices sound again are [QuietWindow]'s and [AlertCoordinator]'s, as for
 * the night.
 *
 * The end is stored as a time of day and as the phone's uptime. Uptime cannot be set, so two hours
 * stay two hours when the clock is; the time of day is what is left after a restart, when the uptime
 * begins at zero again ([bootCount] tells). Its start is stored as the time from there to the end, so
 * that a set clock moves both.
 */
class QuietFor(
    private val kv: KeyValueStore,
    private val uptimeMs: () -> Long,
    private val bootCount: () -> Int,
) {
    /** Starts it at [now]. It was quiet already since [since], when that is earlier. */
    @Synchronized
    fun start(now: Instant, duration: Duration, since: Instant = now) {
        val untilMs = now.toEpochMilli() + duration.toMillis()
        store(untilMs, duration.toMillis(), untilMs - since.toEpochMilli())
    }

    /** Ends it at [now], before its time. */
    @Synchronized
    fun end(now: Instant) {
        since(now)?.let { ended(it.toEpochMilli(), now.toEpochMilli()) }
    }

    /** Since when it is quiet, for the quiet time that runs at [now], or null when none does. */
    @Synchronized
    fun since(now: Instant): Instant? = until(now)?.minusMillis(lengthMs())

    /** Since when it was quiet, for the last quiet time that ended, if that one held at [at]. */
    @Synchronized
    fun endedSince(at: Instant): Instant? {
        val parts = longs(KEY_ENDED)
        if (parts.size != 2 || at.toEpochMilli() !in parts[0]..parts[1]) return null
        return Instant.ofEpochMilli(parts[0])
    }

    /** When the quiet time that runs at [now] ends, or null when none does. */
    @Synchronized
    fun until(now: Instant): Instant? {
        val parts = longs(KEY)
        if (parts.size < 3) return null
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
            ended(untilMs - lengthMs(), untilMs)
            return null
        }
        return Instant.ofEpochMilli(untilMs)
    }

    /** Stores the end anew, after a restart (a new uptime) or a set clock (a new time of day). */
    @Synchronized
    fun rebase(now: Instant) {
        val untilMs = until(now)?.toEpochMilli() ?: return
        store(untilMs, untilMs - now.toEpochMilli(), lengthMs())
    }

    private fun store(untilMs: Long, leftMs: Long, lengthMs: Long) =
        kv.putString(KEY, "$untilMs ${uptimeMs() + leftMs} ${bootCount()} $lengthMs")

    /** From its start to its end. An older app did not store it: then the longest it can be. */
    private fun lengthMs(): Long = longs(KEY).getOrNull(3)?.takeIf { it > 0 } ?: MAX.toMillis()

    private fun ended(sinceMs: Long, endMs: Long) {
        kv.putString(KEY_ENDED, "$sinceMs $endMs")
        kv.putString(KEY, "")
    }

    private fun longs(key: String): List<Long> = kv.getString(key).orEmpty().split(' ').mapNotNull { it.toLongOrNull() }

    companion object {
        /** The choices the app offers. */
        val HOURS = listOf(1, 2, 4)
        private val MAX = Duration.ofHours(HOURS.max().toLong())
        private const val CLOCK_SET_MS = 5_000L
        private const val KEY = "quiet_for_v1"
        private const val KEY_ENDED = "quiet_for_ended_v1"
    }
}
