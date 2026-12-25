package com.zachlatta.intelligence

import android.content.Context
import android.content.SharedPreferences
import org.json.JSONArray
import org.json.JSONObject

/**
 * Minimal key-value storage abstraction so [PendingNoticeStore] runs identically over Android's
 * [SharedPreferences] and in-memory maps during unit tests.
 */
interface KeyValueStore {
    fun getString(key: String): String?
    fun putString(key: String, value: String)
}

class SharedPrefsKeyValueStore(private val prefs: SharedPreferences) : KeyValueStore {
    constructor(context: Context) : this(
        context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE),
    )

    override fun getString(key: String): String? = prefs.getString(key, null)

    override fun putString(key: String, value: String) {
        prefs.edit().putString(key, value).apply()
    }

    companion object {
        private const val PREFS_NAME = "intelligence_alerts_store"
    }
}

data class PendingNotice(
    val eventId: Long,
    val kind: String,
    val conversationId: String,
    val conversationTitle: String,
    val title: String,
    val body: String,
    val url: String,
    val tag: String,
    val urgency: String,
    val alertLevel: String,
    val createdAtMs: Long,
    val receivedAtMs: Long,
    /** Came while it was quiet (the night, or the owner's "Quiet for") and sounds at the end if unread. */
    val awaitingMorningAlarm: Boolean,
    val actions: List<NotificationAction> = emptyList(),
    val botEmoji: String = "",
    val avatarTone: Int? = null,
    val avatarShape: String = "",
    val avatarColor: String = "",
) {
    fun toEvent(): NotificationEvent = NotificationEvent(
        id = eventId,
        kind = kind,
        conversationId = conversationId,
        conversationTitle = conversationTitle,
        title = title,
        body = body,
        url = url,
        tag = tag,
        urgency = urgency,
        alertLevel = alertLevel,
        createdAtMs = createdAtMs,
        actions = actions,
        botEmoji = botEmoji,
        avatarTone = avatarTone,
        avatarShape = avatarShape,
        avatarColor = avatarColor,
    )

    fun effectiveTimeMs(): Long = if (createdAtMs > 0L) createdAtMs else receivedAtMs

    /** Whether [id] names this notice's conversation: the server's id, or the one its URL gives. */
    fun isOf(id: String): Boolean = conversationId == id || UrlNormalizer.conversationIdFromUrl(url) == id
}

/**
 * Persists unread notices, alerted event IDs/fingerprints, and dismissed event IDs across app
 * restarts, updates, and device reboots.
 */
class PendingNoticeStore(private val kv: KeyValueStore) {

    @Synchronized
    fun allPending(): List<PendingNotice> = readNotices()

    @Synchronized
    fun awaitingMorningNotices(): List<PendingNotice> =
        readNotices().filter { it.awaitingMorningAlarm }.sortedBy { it.effectiveTimeMs() }

    @Synchronized
    fun upsert(notice: PendingNotice) {
        val list = readNotices().toMutableList()
        val level = QuietWindow.classify(notice.toEvent())
        // Keep one latest pending notice per (conversationId, level) unless eventId differs during night/late batching.
        if (notice.eventId > 0L) {
            list.removeAll { it.eventId == notice.eventId }
        } else {
            list.removeAll {
                it.conversationId == notice.conversationId &&
                    QuietWindow.classify(it.toEvent()) == level
            }
        }
        list.add(notice)
        val kept = newestOfEachRun(list).toMutableList()
        // Over the limit the oldest go, but one that still has to sound in the morning goes last.
        while (kept.size > MAX_PENDING) {
            kept.removeAt(kept.indexOfFirst { !it.awaitingMorningAlarm }.coerceAtLeast(0))
        }
        writeNotices(kept)
    }

    @Synchronized
    fun markAllAwaitingMorningCleared(): List<PendingNotice> {
        val list = readNotices()
        val awaiting = list.filter { it.awaitingMorningAlarm }.sortedBy { it.effectiveTimeMs() }
        if (awaiting.isEmpty()) return emptyList()
        val updated = list.map { if (it.awaitingMorningAlarm) it.copy(awaitingMorningAlarm = false) else it }
        writeNotices(updated)
        return awaiting
    }

    @Synchronized
    fun removeByConversation(conversationId: String, keep: (PendingNotice) -> Boolean = { false }): List<PendingNotice> =
        removeWhere { it.isOf(conversationId) && !keep(it) }

    /** Removes what the notification [notificationId] of [conversationId] stood for: one level's notices. */
    @Synchronized
    fun removeByNotificationId(conversationId: String, notificationId: Int): List<PendingNotice> =
        removeWhere {
            it.conversationId == conversationId &&
                ConversationNotifier.notificationIdFor(it.conversationId, QuietWindow.classify(it.toEvent())) == notificationId
        }

    @Synchronized
    fun removeByEventIds(ids: Set<Long>): List<PendingNotice> {
        if (ids.isEmpty()) return emptyList()
        return removeWhere { it.eventId in ids }
    }

    /** Removes the notices [ids] that were read on another device, except emergencies. */
    @Synchronized
    fun removeRead(ids: Set<Long>): List<PendingNotice> =
        removeWhere { it.eventId in ids && QuietWindow.classify(it.toEvent()) != AlertLevel.EMERGENCY }

    private fun removeWhere(gone: (PendingNotice) -> Boolean): List<PendingNotice> {
        val (removed, kept) = readNotices().partition(gone)
        if (removed.isNotEmpty()) {
            writeNotices(kept)
            clearFingerprintsFor(removed)
        }
        return removed
    }

    /**
     * Whether [event] already sounded: the same event, or for an urgent notice the same words while
     * the earlier one still waits. Two emergencies with the same words are two emergencies: the server
     * sends at most one in a turn.
     */
    @Synchronized
    fun hasAlerted(event: NotificationEvent, level: AlertLevel): Boolean {
        if (event.id > 0L && event.id in readLongList(KEY_ALERTED_IDS)) {
            return true
        }
        if (level == AlertLevel.EMERGENCY) return false
        val fp = fingerprint(event.conversationId, level, event.title, event.body)
        return fp in readStringList(KEY_ACTIVE_FINGERPRINTS)
    }

    @Synchronized
    fun recordAlerted(event: NotificationEvent, level: AlertLevel) {
        if (event.id > 0L) {
            val ids = readLongList(KEY_ALERTED_IDS).toMutableList()
            ids.remove(event.id)
            ids.add(event.id)
            writeLongList(KEY_ALERTED_IDS, ids.takeLast(MAX_HISTORY_IDS))
        }
        if (level == AlertLevel.EMERGENCY) return
        val fp = fingerprint(event.conversationId, level, event.title, event.body)
        val fps = readStringList(KEY_ACTIVE_FINGERPRINTS).toMutableList()
        fps.remove(fp)
        fps.add(fp)
        writeStringList(KEY_ACTIVE_FINGERPRINTS, fps.takeLast(MAX_HISTORY_IDS))
    }

    // Reconnect can replay a week of closures. Keep that history separate so
    // it never pushes local swipes out of the dismissal history.
    @Synchronized
    fun recordClosed(ids: Set<Long>) {
        val old = readLongList(KEY_CLOSED_IDS)
        val merged = (old + ids).distinct().sorted().takeLast(MAX_HISTORY_IDS)
        if (old != merged) writeLongList(KEY_CLOSED_IDS, merged)
    }

    @Synchronized
    fun isClosed(eventId: Long): Boolean =
        eventId > 0L && eventId in readLongList(KEY_CLOSED_IDS)

    @Synchronized
    fun isDismissed(eventId: Long): Boolean =
        eventId > 0L && eventId in readLongList(KEY_DISMISSED_IDS)

    @Synchronized
    fun recordDismissed(eventIds: Collection<Long>) {
        val valid = eventIds.filter { it > 0L }
        if (valid.isEmpty()) return
        val ids = readLongList(KEY_DISMISSED_IDS).toMutableList()
        for (id in valid) {
            ids.remove(id)
            ids.add(id)
        }
        writeLongList(KEY_DISMISSED_IDS, ids.takeLast(MAX_HISTORY_IDS))
    }

    @Synchronized
    fun containsEventId(eventId: Long): Boolean =
        eventId > 0L && readNotices().any { it.eventId == eventId }

    /**
     * Whether an ordinary [event] was here before: it waits, it was opened or swiped away, or a newer
     * notice of the same run took its place. The stream may deliver one again after a reconnect.
     */
    @Synchronized
    fun wasShown(event: NotificationEvent): Boolean {
        if (event.id <= 0L) return false
        if (isDismissed(event.id)) return true
        return readNotices().any {
            it.eventId == event.id ||
                isOfRun(it.kind) && isOfRun(event.kind) && it.conversationId == event.conversationId && it.eventId > event.id
        }
    }

    /**
     * Only the newest notice of a run at each level: a run asks one thing at a time, so its new ask, or
     * its failure, replaces the ask before it, and a restore after an update shows one and not each in turn.
     */
    private fun newestOfEachRun(notices: List<PendingNotice>): List<PendingNotice> {
        val newest = notices.filter { isOfRun(it.kind) }
            .groupBy { it.conversationId to QuietWindow.classify(it.toEvent()) }
            .mapValues { (_, ofRun) -> ofRun.maxOf { it.eventId } }
        return notices.filter {
            !isOfRun(it.kind) || it.eventId == newest[it.conversationId to QuietWindow.classify(it.toEvent())]
        }
    }

    private fun isOfRun(kind: String): Boolean = kind == "workflow_ask" || kind == "workflow_failed"

    private fun clearFingerprintsFor(removed: List<PendingNotice>) {
        val toRemove = removed.map {
            fingerprint(it.conversationId, QuietWindow.classify(it.toEvent()), it.title, it.body)
        }.toSet()
        if (toRemove.isEmpty()) return
        val fps = readStringList(KEY_ACTIVE_FINGERPRINTS).filterNot { it in toRemove }
        writeStringList(KEY_ACTIVE_FINGERPRINTS, fps)
    }

    private fun fingerprint(convId: String, level: AlertLevel, title: String, body: String): String =
        "${convId.trim()}|${level.name}|${title.trim()}|${body.trim()}"

    private fun readNotices(): List<PendingNotice> {
        val raw = kv.getString(KEY_PENDING_NOTICES) ?: return emptyList()
        if (raw.isBlank()) return emptyList()
        return try {
            val arr = JSONArray(raw)
            val out = mutableListOf<PendingNotice>()
            for (i in 0 until arr.length()) {
                val o = arr.optJSONObject(i) ?: continue
                val convId = o.optString("conversationId", "").trim()
                val url = o.optString("url", "").trim()
                if (convId.isEmpty() || url.isEmpty()) continue
                out.add(
                    PendingNotice(
                        eventId = o.optLong("eventId", 0L),
                        kind = o.optString("kind", "bot_alert"),
                        conversationId = convId,
                        conversationTitle = o.optString("conversationTitle", ""),
                        title = o.optString("title", ""),
                        body = o.optString("body", ""),
                        url = url,
                        tag = o.optString("tag", convId),
                        urgency = o.optString("urgency", "normal"),
                        alertLevel = o.optString("alertLevel", ""),
                        createdAtMs = o.optLong("createdAtMs", 0L),
                        receivedAtMs = o.optLong("receivedAtMs", 0L),
                        awaitingMorningAlarm = o.optBoolean("awaitingMorningAlarm", false),
                        actions = SseParser.parseActions(o.optJSONArray("actions")),
                        botEmoji = o.optString("botEmoji", ""),
                        avatarTone = if (o.has("avatarTone") && !o.isNull("avatarTone")) {
                            o.optInt("avatarTone", -1).takeIf { it >= 0 }
                        } else {
                            null
                        },
                        avatarShape = o.optString("avatarShape", ""),
                        avatarColor = o.optString("avatarColor", ""),
                    ),
                )
            }
            newestOfEachRun(out)
        } catch (_: Exception) {
            emptyList()
        }
    }

    private fun writeNotices(list: List<PendingNotice>) {
        val arr = JSONArray()
        for (n in list) {
            val o = JSONObject().apply {
                put("eventId", n.eventId)
                put("kind", n.kind)
                put("conversationId", n.conversationId)
                put("conversationTitle", n.conversationTitle)
                put("title", n.title)
                put("body", n.body)
                put("url", n.url)
                put("tag", n.tag)
                put("urgency", n.urgency)
                put("alertLevel", n.alertLevel)
                put("createdAtMs", n.createdAtMs)
                put("receivedAtMs", n.receivedAtMs)
                put("awaitingMorningAlarm", n.awaitingMorningAlarm)
                if (n.botEmoji.isNotEmpty()) put("botEmoji", n.botEmoji)
                if (n.avatarTone != null) put("avatarTone", n.avatarTone)
                if (n.avatarShape.isNotEmpty()) put("avatarShape", n.avatarShape)
                if (n.avatarColor.isNotEmpty()) put("avatarColor", n.avatarColor)
                if (n.actions.isNotEmpty()) {
                    val acts = JSONArray()
                    for (a in n.actions) {
                        acts.put(
                            JSONObject().apply {
                                put("action", a.action)
                                put("title", a.title)
                                put("url", a.url)
                            },
                        )
                    }
                    put("actions", acts)
                }
            }
            arr.put(o)
        }
        kv.putString(KEY_PENDING_NOTICES, arr.toString())
    }

    private fun readLongList(key: String): List<Long> {
        val raw = kv.getString(key) ?: return emptyList()
        if (raw.isBlank()) return emptyList()
        return try {
            val arr = JSONArray(raw)
            (0 until arr.length()).map { arr.optLong(it, 0L) }.filter { it > 0L }
        } catch (_: Exception) {
            emptyList()
        }
    }

    private fun writeLongList(key: String, list: List<Long>) {
        val arr = JSONArray()
        for (v in list) arr.put(v)
        kv.putString(key, arr.toString())
    }

    private fun readStringList(key: String): List<String> {
        val raw = kv.getString(key) ?: return emptyList()
        if (raw.isBlank()) return emptyList()
        return try {
            val arr = JSONArray(raw)
            (0 until arr.length()).mapNotNull { arr.optString(it, "").takeIf { s -> s.isNotEmpty() } }
        } catch (_: Exception) {
            emptyList()
        }
    }

    private fun writeStringList(key: String, list: List<String>) {
        val arr = JSONArray()
        for (v in list) arr.put(v)
        kv.putString(key, arr.toString())
    }

    companion object {
        private const val KEY_PENDING_NOTICES = "pending_notices_v1"
        private const val KEY_ALERTED_IDS = "alerted_event_ids_v1"
        private const val KEY_ACTIVE_FINGERPRINTS = "active_alert_fingerprints_v1"
        private const val KEY_CLOSED_IDS = "closed_event_ids_v1"
        private const val KEY_DISMISSED_IDS = "dismissed_event_ids_v1"
        private const val MAX_PENDING = 50
        private const val MAX_HISTORY_IDS = 250
    }
}
