package com.zachlatta.intelligence

import org.json.JSONArray
import org.json.JSONObject
import java.time.Instant

data class SseEvent(
    val event: String,
    val id: String,
    val data: String,
)

data class NotificationEvent(
    val id: Long,
    val kind: String,
    val conversationId: String,
    val conversationTitle: String,
    val title: String,
    val body: String,
    val url: String,
    val tag: String,
    val urgency: String = "normal",
    /** Top alert level above urgent ("emergency" or ""). Emergency events keep urgency = "urgent" for older apps. */
    val alertLevel: String = "",
    /** Server-side creation timestamp in epoch milliseconds (0 if omitted). */
    val createdAtMs: Long = 0L,
    /** The notice's buttons (Retry on a run where nothing ran); empty for most events. */
    val actions: List<NotificationAction> = emptyList(),
    /** Optional bot picture metadata hydrated from /bots for conversation bubbles. */
    val botEmoji: String = "",
    val avatarTone: Int? = null,
    /** The bot's character (Mascot); empty from a server older than characters. */
    val avatarShape: String = "",
    val avatarColor: String = "",
)

/**
 * Payload of an SSE `conversation_read` event, sent when the owner reads notices' messages on another
 * device, and for all of the past week's on every connect.
 */
data class ConversationReadEvent(
    val conversationId: String,
    /** The [NotificationEvent.id]s of its notices that are read; its other notices are not. */
    val eventIds: Set<Long>,
)

/**
 * One button on a notification: [url] is a same-origin JSON route under /api/ that a tap POSTs to
 * (e.g. Retry: /api/workflow-runs/<id>/retry).
 */
data class NotificationAction(
    val action: String,
    val title: String,
    val url: String,
)

/**
 * Incremental Server-Sent Events line parser.
 * Feed lines one at a time via [feedLine]; returns an [SseEvent] when a blank line terminates a frame.
 */
class SseParser {
    private var eventType: String = "message"
    private var eventId: String = ""
    private val dataLines = mutableListOf<String>()

    fun feedLine(rawLine: String): SseEvent? {
        val line = rawLine.trimEnd('\r')
        if (line.isEmpty()) {
            if (dataLines.isEmpty() && eventId.isEmpty() && eventType == "message") {
                return null
            }
            val emitted = SseEvent(
                event = eventType,
                id = eventId,
                data = dataLines.joinToString("\n"),
            )
            eventType = "message"
            dataLines.clear()
            return emitted
        }
        if (line.startsWith(":")) {
            return null // SSE comment / keepalive
        }
        val colon = line.indexOf(':')
        val field: String
        val value: String
        if (colon == -1) {
            field = line
            value = ""
        } else {
            field = line.substring(0, colon)
            val rest = line.substring(colon + 1)
            value = if (rest.startsWith(" ")) rest.substring(1) else rest
        }
        when (field) {
            "event" -> eventType = value
            "id" -> if (!value.contains('\u0000')) eventId = value
            "data" -> dataLines.add(value)
        }
        return null
    }

    companion object {
        /** Keeps the actions whose URL is a root-relative /api/ route, with a name and a label. */
        fun parseActions(arr: JSONArray?): List<NotificationAction> {
            if (arr == null) return emptyList()
            val out = mutableListOf<NotificationAction>()
            for (i in 0 until arr.length()) {
                val a = arr.optJSONObject(i) ?: continue
                val action = a.optString("action", "").trim()
                val title = a.optString("title", "").trim()
                val url = a.optString("url", "").trim()
                if (action.isEmpty() || title.isEmpty() || !NotificationActions.isApiPath(url)) continue
                out.add(NotificationAction(action, title.take(40), url))
            }
            return out
        }

        fun parseNotificationEvent(json: String): NotificationEvent? {
            if (json.isBlank()) return null
            return try {
                val obj = JSONObject(json)
                val convId = obj.optString("conversationId", "").trim()
                val title = obj.optString("title", "").trim()
                val body = obj.optString("body", "").trim()
                val url = obj.optString("url", "").trim()
                if (convId.isEmpty() || url.isEmpty()) return null
                val avatarTone = if (obj.has("avatarTone") && !obj.isNull("avatarTone")) {
                    obj.optInt("avatarTone", -1).takeIf { it >= 0 }
                } else {
                    null
                }
                NotificationEvent(
                    id = obj.optLong("id", 0L),
                    kind = obj.optString("kind", "workflow_ask").trim(),
                    conversationId = convId,
                    conversationTitle = obj.optString("conversationTitle", "").trim().ifEmpty { title.ifEmpty { "Intelligence" } },
                    title = title.ifEmpty { "Intelligence" },
                    body = body.ifEmpty { "New update" },
                    url = url,
                    tag = obj.optString("tag", convId).trim(),
                    urgency = obj.optString("urgency", "normal").trim().lowercase().ifEmpty { "normal" },
                    alertLevel = obj.optString("alertLevel", "").trim().lowercase(),
                    createdAtMs = parseIsoTimestampMs(obj.optString("createdAt", "")),
                    actions = parseActions(obj.optJSONArray("actions")),
                    botEmoji = obj.optString("botEmoji", "").trim(),
                    avatarTone = avatarTone,
                    avatarShape = obj.optString("avatarShape", "").trim(),
                    avatarColor = obj.optString("avatarColor", "").trim(),
                )
            } catch (_: Exception) {
                null
            }
        }

        fun parseConversationReadEvent(json: String): ConversationReadEvent? {
            if (json.isBlank()) return null
            return try {
                val obj = JSONObject(json)
                val convId = obj.optString("conversationId", "").trim()
                val arr = obj.optJSONArray("eventIds") ?: return null
                val ids = (0 until arr.length()).map { arr.optLong(it, 0L) }.filter { it > 0L }.toSet()
                if (convId.isEmpty() || ids.isEmpty()) return null
                ConversationReadEvent(conversationId = convId, eventIds = ids)
            } catch (_: Exception) {
                null
            }
        }

        fun parseIsoTimestampMs(raw: String?): Long {
            val s = raw?.trim().orEmpty()
            if (s.isEmpty()) return 0L
            return try {
                Instant.parse(s).toEpochMilli()
            } catch (_: Exception) {
                0L
            }
        }
    }
}
