package com.zachlatta.intelligence

import android.app.Application
import android.app.NotificationManager
import android.content.Intent
import android.os.Looper
import android.webkit.CookieManager
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.android.controller.ServiceController
import org.robolectric.annotation.Config
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread

/** The real service against a small server on this machine: which stream is open, and what it may still do. */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class NotificationStreamServiceTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()
    private val server = StreamServer()
    private lateinit var service: ServiceController<NotificationStreamService>

    @Before
    fun setUp() {
        // A new process: the app's singleton keeps the last test's.
        AlertRuntime::class.java.getDeclaredField("instance").apply { isAccessible = true }.set(null, null)
        CookieManager.getInstance().setCookie(server.url, "intelligence_session=example")
        AppPrefs(app).apply {
            serverUrl = server.url
            quietStartMinutes = 0 // no night: the tests run at any hour
            quietEndMinutes = 0
        }
        service = Robolectric.buildService(NotificationStreamService::class.java).create()
    }

    @After
    fun tearDown() = server.close()

    private fun start(action: String? = null) {
        service.withIntent(Intent(action)).startCommand(0, 1)
    }

    private fun reconnect() = start(NotificationStreamService.ACTION_RECONNECT)

    private val status: String get() = ActiveConversationTracker.streamStatus.value

    private fun serviceNoticeText(): String? =
        shadowOf(app.getSystemService(NotificationManager::class.java))
            .getNotification(ConversationNotifier.SERVICE_NOTIFICATION_ID)
            ?.extras?.getCharSequence("android.text")?.toString()

    private fun eventually(what: String, check: () -> Boolean) {
        val end = System.nanoTime() + TimeUnit.SECONDS.toNanos(10)
        while (!check()) {
            assertTrue(what, System.nanoTime() < end)
            shadowOf(Looper.getMainLooper()).idle()
            Thread.sleep(5)
        }
    }

    private fun connected(count: Int) = eventually("connection $count is up") {
        server.streams.size == count && status.startsWith("Connected")
    }

    private fun notice(id: Long) = """{"id":$id,"kind":"bot_reply","conversationId":"bot-example",""" +
        """"title":"Example","body":"Fictional notice $id","url":"/bots/example"}"""

    /** Runs [action] while a notice of the first stream is being handled, and lets it finish meanwhile. */
    private fun duringANotice(action: () -> Unit) {
        val held = CountDownLatch(1)
        val release = CountDownLatch(1)
        val coordinator = AlertRuntime.coordinator(app)
        val holder = thread {
            synchronized(coordinator) {
                held.countDown()
                release.await(10, TimeUnit.SECONDS)
            }
        }
        held.await()
        server.streams[0].send("notification", 7, notice(7))
        eventually("the notice is being handled") { AppPrefs(app).lastEventId == "7" }
        val releaser = thread {
            Thread.sleep(300)
            release.countDown()
        }
        action()
        releaser.join()
        holder.join()
    }

    @Test
    fun plainStartsKeepTheOpenStream() {
        start()
        connected(1)
        repeat(20) { start() }
        Thread.sleep(200)
        assertEquals(1, server.streams.size)
        service.destroy()
    }

    @Test
    fun aReplacedStreamEndsAndSaysNothingMore() {
        start()
        connected(1)
        duringANotice {
            reconnect()
            eventually("the new stream is asked for") { server.streams.size == 2 }
        }
        eventually("the first stream is closed") { server.streams[0].isClosed }
        Thread.sleep(300) // whatever the first one still had to say
        assertEquals("one stream is open", 1, server.streams.count { !it.isClosed })
        assertTrue("the status is the new stream's: $status", status.startsWith("Connected"))

        server.streams[1].send("notification", 8, notice(8))
        eventually("the new stream is read") { AppPrefs(app).lastEventId == "8" }
        service.destroy()
        eventually("the service's end closes the new stream too") { server.streams[1].isClosed }
    }

    @Test
    fun aStoppedServiceSaysNothingMore() {
        start()
        connected(1)
        duringANotice { service.destroy() }
        eventually("its stream is closed") { server.streams[0].isClosed }
        Thread.sleep(300)
        assertEquals("Disconnected", status)
        assertEquals(1, server.streams.size)
    }

    @Test
    fun aLostStreamComesBackFromTheLastNotice() {
        start()
        connected(1)
        server.streams[0].send("notification", 7, notice(7))
        eventually("the notice is read") { AppPrefs(app).lastEventId == "7" }
        val text = serviceNoticeText()
        server.streams[0].close()
        eventually("it is opened again") { server.streams.size == 2 }
        assertTrue(server.streams[1].request.any { it.equals("Last-Event-ID: 7", ignoreCase = true) })
        assertEquals(text, serviceNoticeText())
        service.destroy()
    }

    @Test
    fun manyReconnectsLeaveOneStream() {
        start()
        repeat(10) { reconnect() }
        eventually("one stream is open") { server.streams.count { !it.isClosed } == 1 && status.startsWith("Connected") }
        Thread.sleep(300)
        assertEquals(1, server.streams.count { !it.isClosed })
        service.destroy()
        eventually("and none after the end") { server.streams.none { !it.isClosed } }
    }
}

/** Answers every request with an event stream that stays open until the app or [Stream.close] ends it. */
private class StreamServer {
    private val socket = ServerSocket(0, 50, InetAddress.getByName("127.0.0.1"))
    val url = "http://127.0.0.1:${socket.localPort}"
    val streams = CopyOnWriteArrayList<Stream>()

    init {
        thread(isDaemon = true) {
            while (true) {
                val client = try {
                    socket.accept()
                } catch (_: java.io.IOException) {
                    return@thread
                }
                thread(isDaemon = true) { serve(client) }
            }
        }
    }

    private fun serve(client: Socket) {
        try {
            val lines = client.getInputStream().bufferedReader()
            val request = generateSequence { lines.readLine() }.takeWhile { it.isNotEmpty() }.toList()
            if (request.isEmpty()) return
            client.getOutputStream().apply {
                write("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n".toByteArray())
                flush()
            }
            val stream = Stream(client, request)
            streams.add(stream)
            while (lines.read() >= 0) Unit
            stream.close()
        } catch (_: java.io.IOException) {
            streams.find { it.isOf(client) }?.close()
        }
    }

    fun close() {
        socket.close()
        streams.forEach { it.close() }
    }

    class Stream(private val client: Socket, val request: List<String>) {
        @Volatile
        var isClosed = false
            private set

        fun isOf(other: Socket) = client === other

        fun send(event: String, id: Long, data: String) {
            client.getOutputStream().apply {
                write("event: $event\nid: $id\ndata: $data\n\n".toByteArray())
                flush()
            }
        }

        fun close() {
            isClosed = true
            client.close()
        }
    }
}
