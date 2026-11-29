package com.zachlatta.intelligence

import org.json.JSONObject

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
        fun parseNotificationEvent(json: String): NotificationEvent? {
            if (json.isBlank()) return null
            return try {
                val obj = JSONObject(json)
                val convId = obj.optString("conversationId", "").trim()
                val title = obj.optString("title", "").trim()
                val body = obj.optString("body", "").trim()
                val url = obj.optString("url", "").trim()
                if (convId.isEmpty() || url.isEmpty()) return null
                NotificationEvent(
                    id = obj.optLong("id", 0L),
                    kind = obj.optString("kind", "grimm_reply").trim(),
                    conversationId = convId,
                    conversationTitle = obj.optString("conversationTitle", "").trim().ifEmpty { title.ifEmpty { "Intelligence" } },
                    title = title.ifEmpty { "Intelligence" },
                    body = body.ifEmpty { "New update" },
                    url = url,
                    tag = obj.optString("tag", convId).trim(),
                )
            } catch (_: Exception) {
                null
            }
        }
    }
}
