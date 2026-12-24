package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/**
 * Invoked by Android when the user explicitly dismisses a floating bot bubble (drags it to the
 * dismiss target). Marks the bot's current notices as bubble-dismissed while leaving unread shade
 * notices and their message history intact, so the bot's later notices still arrive and bubble.
 */
class BubbleDismissReceiver : BroadcastReceiver() {
    companion object {
        const val ACTION_BUBBLE_DISMISSED = "${BuildConfig.APPLICATION_ID}.BUBBLE_DISMISSED"
        const val EXTRA_CONVERSATION_ID = "conversation_id"
    }

    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != ACTION_BUBBLE_DISMISSED) return
        val convId = intent.getStringExtra(EXTRA_CONVERSATION_ID)?.trim().orEmpty()
        if (convId.isEmpty()) return
        ConversationNotifier(context).onBubbleDismissed(convId)
    }
}
