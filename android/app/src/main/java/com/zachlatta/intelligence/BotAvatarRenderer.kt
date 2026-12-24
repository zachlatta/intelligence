package com.zachlatta.intelligence

import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.LinearGradient
import android.graphics.Paint
import android.graphics.Shader
import android.graphics.Typeface
import androidx.core.graphics.drawable.IconCompat
import java.net.URI
import kotlin.math.cos
import kotlin.math.sin

/**
 * Renders a bot's picture to match Intelligence's /bots web UI: its emoji (or first letter of its
 * name) centered on its slug-hashed gradient tone, drawn as a full-bleed adaptive icon bitmap so
 * Android's circular/squircle bubble and conversation masks never clip or show borders.
 */
object BotAvatarRenderer {

    private const val BOT_TONES = 8
    private const val ICON_SIZE_PX = 192
    private const val MAX_CACHE_SIZE = 32

    data class BotAvatarSpec(
        val glyph: String,
        val tone: Int,
    )

    // Exact 8 gradient pairs from internal/web/ts/bots_next.css (.tone-0 .. .tone-7, 140deg).
    private val TONE_PALETTE: Array<Pair<Int, Int>> = arrayOf(
        Pair(0xFF6E56CF.toInt(), 0xFF9B87F5.toInt()), // tone-0
        Pair(0xFF0B84E8.toInt(), 0xFF5CB8F5.toInt()), // tone-1
        Pair(0xFF0F9A8A.toInt(), 0xFF4FC7AE.toInt()), // tone-2
        Pair(0xFFD93B63.toInt(), 0xFFF2809A.toInt()), // tone-3
        Pair(0xFFEE6A1A.toInt(), 0xFFFDAA5E.toInt()), // tone-4
        Pair(0xFF2B9A62.toInt(), 0xFF66C592.toInt()), // tone-5
        Pair(0xFFC43C94.toInt(), 0xFFE27FC7.toInt()), // tone-6
        Pair(0xFF3D5FD9.toInt(), 0xFF8AA2FF.toInt()), // tone-7
    )

    private val bitmapCache = object : LinkedHashMap<BotAvatarSpec, Bitmap>(MAX_CACHE_SIZE + 1, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<BotAvatarSpec, Bitmap>?): Boolean =
            size > MAX_CACHE_SIZE
    }

    /** Matches botRow.Avatar() in internal/web/bots_pages.go: emoji if set, else first letter. */
    fun avatarGlyph(emoji: String, name: String): String {
        val trimmedEmoji = emoji.trim()
        if (trimmedEmoji.isNotEmpty()) return trimmedEmoji
        val trimmedName = name.trim()
        if (trimmedName.isEmpty()) return "?"
        val cp = trimmedName.codePointAt(0)
        return String(Character.toChars(cp)).uppercase()
    }

    fun slugFromBotUrl(url: String?): String? {
        if (url.isNullOrBlank()) return null
        return try {
            val path = URI(url.trim()).path ?: return null
            val parts = path.trim('/').split('/')
            if (parts.size >= 2 && parts[0] == "bots" && parts[1].isNotBlank()) parts[1] else null
        } catch (_: Exception) {
            null
        }
    }

    /** Matches botToneForSlug() in internal/web/bots_pages.go (FNV-1a 32-bit mod 8). */
    fun toneForSlug(slug: String): Int {
        var hash: Long = 0x811c9dc5L
        for (b in slug.toByteArray(Charsets.UTF_8)) {
            hash = hash xor (b.toLong() and 0xffL)
            hash = (hash * 0x01000193L) and 0xffffffffL
        }
        return (hash % BOT_TONES).toInt()
    }

    fun toneColors(tone: Int): Pair<Int, Int> {
        val idx = ((tone % BOT_TONES) + BOT_TONES) % BOT_TONES
        return TONE_PALETTE[idx]
    }

    fun specFor(event: NotificationEvent): BotAvatarSpec {
        val glyph = avatarGlyph(event.botEmoji, event.conversationTitle.ifBlank { event.title })
        val tone = event.avatarTone?.let { ((it % BOT_TONES) + BOT_TONES) % BOT_TONES }
            ?: slugFromBotUrl(event.url)?.let { toneForSlug(it) }
            ?: toneForSlug(event.conversationId)
        return BotAvatarSpec(glyph = glyph, tone = tone)
    }

    fun renderAdaptiveIcon(spec: BotAvatarSpec): IconCompat {
        val bmp = synchronized(bitmapCache) {
            bitmapCache[spec] ?: drawBitmap(spec).also { bitmapCache[spec] = it }
        }
        return IconCompat.createWithAdaptiveBitmap(bmp)
    }

    private fun drawBitmap(spec: BotAvatarSpec): Bitmap {
        val size = ICON_SIZE_PX
        val bitmap = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888)
        val canvas = Canvas(bitmap)

        // Draw CSS linear-gradient(140deg, start, end) full-bleed across the 108dp adaptive canvas.
        val (startColor, endColor) = toneColors(spec.tone)
        val rad = Math.toRadians(140.0)
        val dx = sin(rad).toFloat()
        val dy = -cos(rad).toFloat()
        val half = size / 2f
        val bgPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                half - dx * half,
                half - dy * half,
                half + dx * half,
                half + dy * half,
                startColor,
                endColor,
                Shader.TileMode.CLAMP,
            )
        }
        canvas.drawRect(0f, 0f, size.toFloat(), size.toFloat(), bgPaint)

        // Adaptive icons guarantee the inner 66/108 (~61%) circle is never clipped; size glyph to fit.
        val isSingleAsciiLetter = spec.glyph.length == 1 && spec.glyph[0].code < 128
        val textPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.WHITE
            textAlign = Paint.Align.CENTER
            textSize = if (isSingleAsciiLetter) size * 0.42f else size * 0.40f
            typeface = Typeface.create(Typeface.DEFAULT, Typeface.BOLD)
        }
        val fm = textPaint.fontMetrics
        val baseline = half - (fm.ascent + fm.descent) / 2f
        canvas.drawText(spec.glyph, half, baseline, textPaint)
        return bitmap
    }
}
