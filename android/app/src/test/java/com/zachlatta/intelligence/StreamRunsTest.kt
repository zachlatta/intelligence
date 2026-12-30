package com.zachlatta.intelligence

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.awaitCancellation
import okhttp3.Call
import okhttp3.OkHttpClient
import okhttp3.Request
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/** A stream that was replaced or stopped changes nothing more, and its call never outlives it. */
class StreamRunsTest {
    private val runs = StreamRuns(CoroutineScope(Dispatchers.Unconfined))
    private val started = mutableListOf<StreamRuns.Run>()

    private fun open() = runs.replace { run ->
        started.add(run)
        awaitCancellation()
    }

    private fun call(): Call = OkHttpClient().newCall(Request.Builder().url("https://example.com").build())

    @Test
    fun onlyTheLatestRunMayChangeAnything() {
        assertFalse(runs.isActive)
        val said = mutableListOf<Int>()
        repeat(3) { open() }
        assertTrue(runs.isActive)
        started.forEachIndexed { i, run -> run.ifActive { said.add(i) } }
        assertEquals(listOf(2), said)
        assertEquals(listOf(false, false, true), started.map { it.isActive })

        runs.stop()
        assertFalse(runs.isActive)
        started.forEachIndexed { i, run -> run.ifActive { said.add(i) } }
        assertEquals(listOf(2), said)

        open()
        assertTrue("a stopped stream can be opened again", runs.isActive && started.last().isActive)
    }

    @Test
    fun theEndCancelsTheCallOfItsOwnRunOnly() {
        open()
        val first = call().also { started[0].own(it) }
        open()
        val second = call().also { started[1].own(it) }
        assertTrue(first.isCanceled())
        assertFalse(second.isCanceled())
        runs.stop()
        assertTrue(second.isCanceled())
    }

    @Test
    fun aCallMadeAfterTheEndIsCancelledAtOnce() {
        open()
        open()
        val late = call().also { started[0].own(it) }
        assertTrue(late.isCanceled())
    }

    @Test
    fun aRunThatFinishedByItselfIsNotActive() {
        runs.replace { }
        assertFalse(runs.isActive)
    }
}
