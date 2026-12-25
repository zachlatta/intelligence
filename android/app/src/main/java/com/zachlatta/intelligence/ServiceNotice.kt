package com.zachlatta.intelligence

/**
 * What the foreground service's notification says, and when it is posted again. Each post is an update
 * the phone counts and may show, so the ordinary reconnects of the stream (a server restart, a change of
 * network) leave it alone: it changes when the stream has been away for [OFFLINE_AFTER_MS], when it is
 * back, and when the owner has something to do. Settings shows every step
 * ([ActiveConversationTracker.streamStatus]).
 */
class ServiceNotice(
    initial: String,
    private val connected: String,
    private val offline: String,
    private val uptimeMs: () -> Long,
    private val post: (String) -> Unit,
) {
    private var shown = initial
    private var awaySinceMs: Long? = null

    /** The stream is open. */
    @Synchronized
    fun onConnected() {
        awaySinceMs = null
        show(connected)
    }

    /** The stream is being opened, or failed and is tried again by itself. */
    @Synchronized
    fun onReconnecting() {
        val now = uptimeMs()
        val since = awaySinceMs ?: now.also { awaySinceMs = it }
        if (now - since >= OFFLINE_AFTER_MS) show(offline)
    }

    /** Only the owner can go on from here, by doing what [text] says. */
    @Synchronized
    fun onOwnerNeeded(text: String) {
        awaySinceMs = null
        show(text)
    }

    private fun show(text: String) {
        if (text == shown) return
        shown = text
        post(text)
    }

    companion object {
        /** Longer than a deploy of the server takes. */
        const val OFFLINE_AFTER_MS = 5 * 60_000L
    }
}
