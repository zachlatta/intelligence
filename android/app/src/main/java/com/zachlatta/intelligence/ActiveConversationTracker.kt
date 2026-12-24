package com.zachlatta.intelligence

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.util.concurrent.ConcurrentHashMap

/**
 * Tracks currently foregrounded conversations per window (MainActivity and each expanded
 * BubbleActivity), so a chat already on screen is not notified again while a collapsed bubble
 * never counts as on screen, and publishes live SSE stream connection state for the UI.
 */
object ActiveConversationTracker {

    private data class WindowState(
        val ids: Set<String>,
        val isBubble: Boolean,
    )

    private val visibleWindows = ConcurrentHashMap<String, WindowState>()

    /** Bidirectional alias sets between canonical bot IDs ("bot-<uuid>") and URL IDs ("bot-<slug>"). */
    private val aliasMap = ConcurrentHashMap<String, MutableSet<String>>()

    private val _streamStatus = MutableStateFlow("Not connected")
    val streamStatus: StateFlow<String> = _streamStatus.asStateFlow()

    fun registerBotAlias(canonicalId: String, urlConversationId: String?) {
        val a = canonicalId.trim()
        val b = urlConversationId?.trim().orEmpty()
        if (a.isEmpty() || b.isEmpty() || a == b) return
        val merged = ConcurrentHashMap.newKeySet<String>()
        merged.add(a)
        merged.add(b)
        aliasMap[a]?.let { merged.addAll(it) }
        aliasMap[b]?.let { merged.addAll(it) }
        for (k in merged) {
            aliasMap[k] = merged
        }
    }

    fun aliasesFor(conversationId: String): Set<String> {
        val trimmed = conversationId.trim()
        if (trimmed.isEmpty()) return emptySet()
        val known = aliasMap[trimmed]
        return if (known != null) known.toSet() else setOf(trimmed)
    }

    fun setVisible(activityKey: String, conversationId: String?) {
        if (conversationId.isNullOrBlank()) {
            visibleWindows.remove(activityKey)
        } else {
            setWindowVisible(
                windowKey = activityKey,
                conversationIds = setOf(conversationId),
                isBubble = activityKey.startsWith("bubble-"),
            )
        }
    }

    fun setWindowVisible(windowKey: String, conversationIds: Set<String>, isBubble: Boolean) {
        val expanded = mutableSetOf<String>()
        for (id in conversationIds) {
            expanded.addAll(aliasesFor(id))
        }
        if (expanded.isEmpty()) {
            visibleWindows.remove(windowKey)
        } else {
            visibleWindows[windowKey] = WindowState(ids = expanded, isBubble = isBubble)
        }
    }

    fun clearVisible(activityKey: String) {
        visibleWindows.remove(activityKey)
    }

    fun isConversationVisible(conversationId: String): Boolean =
        isAnyConversationVisible(listOf(conversationId))

    fun isAnyConversationVisible(conversationIds: Collection<String>): Boolean {
        val lookup = expand(conversationIds)
        if (lookup.isEmpty()) return false
        return visibleWindows.values.any { window -> window.ids.any { it in lookup } }
    }

    fun isAnyConversationVisibleInMain(conversationIds: Collection<String>): Boolean {
        val lookup = expand(conversationIds)
        if (lookup.isEmpty()) return false
        return visibleWindows.values.any { window -> !window.isBubble && window.ids.any { it in lookup } }
    }

    fun isAnyConversationVisibleInBubble(conversationIds: Collection<String>): Boolean {
        val lookup = expand(conversationIds)
        if (lookup.isEmpty()) return false
        return visibleWindows.values.any { window -> window.isBubble && window.ids.any { it in lookup } }
    }

    fun updateStreamStatus(status: String) {
        _streamStatus.value = status
    }

    internal fun resetForTest() {
        visibleWindows.clear()
        aliasMap.clear()
    }

    private fun expand(ids: Collection<String>): Set<String> {
        val out = mutableSetOf<String>()
        for (id in ids) {
            out.addAll(aliasesFor(id))
        }
        return out
    }
}
