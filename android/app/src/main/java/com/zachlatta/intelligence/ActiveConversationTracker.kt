package com.zachlatta.intelligence

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.util.concurrent.ConcurrentHashMap

/**
 * Tracks currently foregrounded conversations (in MainActivity), so a chat already on screen is not notified again,
 * and publishes live SSE stream connection state for the UI.
 */
object ActiveConversationTracker {
    private val visibleConversations = ConcurrentHashMap<String, String>() // activityKey -> conversationId

    private val _streamStatus = MutableStateFlow("Not connected")
    val streamStatus: StateFlow<String> = _streamStatus.asStateFlow()

    fun setVisible(activityKey: String, conversationId: String?) {
        if (conversationId.isNullOrBlank()) {
            visibleConversations.remove(activityKey)
        } else {
            visibleConversations[activityKey] = conversationId
        }
    }

    fun clearVisible(activityKey: String) {
        visibleConversations.remove(activityKey)
    }

    fun isConversationVisible(conversationId: String): Boolean {
        return visibleConversations.values.contains(conversationId)
    }

    fun updateStreamStatus(status: String) {
        _streamStatus.value = status
    }
}
