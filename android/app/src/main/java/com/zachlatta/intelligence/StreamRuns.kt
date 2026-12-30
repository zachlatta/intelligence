package com.zachlatta.intelligence

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import okhttp3.Call

/**
 * Runs one notification stream at a time in [scope]. [replace] and [stop] end the run before: its call is
 * cancelled, and once they return it changes nothing more, however far its thread had come. Both are
 * called on the main thread.
 */
class StreamRuns(private val scope: CoroutineScope) {
    private var current: Run? = null
    private var job: Job? = null

    val isActive: Boolean get() = job?.isActive == true

    fun replace(body: suspend (Run) -> Unit) {
        stop()
        val run = Run()
        current = run
        job = scope.launch { body(run) }
    }

    fun stop() {
        current?.end()
        job?.cancel()
    }

    class Run {
        private var ended = false
        private var call: Call? = null

        val isActive: Boolean @Synchronized get() = !ended

        /** Does [change] unless this run has ended. An end meanwhile waits until it is done. */
        @Synchronized
        fun ifActive(change: () -> Unit) {
            if (!ended) change()
        }

        /** [call] is cancelled when this run ends, or now if it has. */
        @Synchronized
        fun own(call: Call) {
            this.call = call
            if (ended) call.cancel()
        }

        @Synchronized
        internal fun end() {
            ended = true
            call?.cancel()
        }
    }
}
