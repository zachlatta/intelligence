package com.zachlatta.intelligence

/**
 * The bots' characters, as /bots draws them: 14 shapes and 11 colours, and which a bot has when none
 * was chosen. The same outlines are in internal/web/ts/bots_next/mascot_shapes.ts, and the colours are
 * its dark ones (bots_next/mascot.css); TestCharactersAreTheSameEverywhere holds them together.
 */
object Mascot {
    /** An outline on a 64 by 64 grid, where the middle of its face is, and how far it tilts, in degrees. */
    data class Shape(val path: String, val faceX: Float, val faceY: Float, val tilt: Float)

    data class Look(val shape: String, val color: String)

    const val GRID = 64f
    const val EYES = 0xFF0D0E10.toInt()
    const val EYE_APART = 6.5f
    const val EYE_WIDTH = 6f
    const val EYE_HEIGHT = 13f

    val SHAPES: Map<String, Shape> = linkedMapOf(
        "orb" to Shape(
            "M32,4A28,28 0 1 1 32,60A28,28 0 1 1 32,4Z",
            32f, 31f, 0f,
        ),
        "cloud" to Shape(
            "M22,51.4A13,13 0 0 1 8.8,29.8A12.5,12.5 0 0 1 22.8,13.2A14.5,14.5 0 0 1 49.5,20.2" +
                "A12,12 0 0 1 56.3,40.2A11.5,11.5 0 0 1 40.3,53A13,13 0 0 1 22,51.4Z",
            32.5f, 33f, 0f,
        ),
        "squircle" to Shape(
            "M8.5,17A8.5,8.5 0 0 1 17,8.5L47,8.5A8.5,8.5 0 0 1 55.5,17L55.5,47A8.5,8.5 0 0 1 47,55.5L17,55.5" +
                "A8.5,8.5 0 0 1 8.5,47Z",
            32f, 31.5f, 14f,
        ),
        "spark" to Shape(
            "M26.9,10.4A5.6,5.6 0 0 1 37.1,10.4L40.9,18.6A9,9 0 0 0 45.4,23.1L53.6,26.9A5.6,5.6 0 0 1 53.6,37.1" +
                "L45.4,40.9A9,9 0 0 0 40.9,45.4L37.1,53.6A5.6,5.6 0 0 1 26.9,53.6L23.1,45.4A9,9 0 0 0 18.6,40.9" +
                "L10.4,37.1A5.6,5.6 0 0 1 10.4,26.9L18.6,23.1A9,9 0 0 0 23.1,18.6Z",
            32f, 32f, 8f,
        ),
        "clover" to Shape(
            "M13,32A13.5,13.5 0 1 1 32,13A13.5,13.5 0 1 1 51,32A13.5,13.5 0 1 1 32,51A13.5,13.5 0 1 1 13,32Z",
            32f, 32f, 12f,
        ),
        "heart" to Shape(
            "M32,57C28.5,57 26,54.8 21.5,50.6C12,41.8 4.5,35 4.5,23.8C4.5,14.6 11,8 19.2,8C24.4,8 29,10.4 32,14.4" +
                "C35,10.4 39.6,8 44.8,8C53,8 59.5,14.6 59.5,23.8C59.5,35 52,41.8 42.5,50.6C38,54.8 35.5,57 32,57Z",
            32f, 28.5f, -8f,
        ),
        "flower" to Shape(
            "M21.3,13.5A10.7,10.7 0 0 1 42.7,13.5A10.7,10.7 0 0 1 53.4,32A10.7,10.7 0 0 1 42.7,50.5" +
                "A10.7,10.7 0 0 1 21.3,50.5A10.7,10.7 0 0 1 10.6,32A10.7,10.7 0 0 1 21.3,13.5Z",
            32f, 32f, 10f,
        ),
        "drop" to Shape(
            "M27.6,7.7A5.5,5.5 0 0 1 36.4,7.7L49.1,24.5A21.5,21.5 0 1 1 14.9,24.5Z",
            32f, 38f, -12f,
        ),
        "pill" to Shape(
            "M22,14L42,14A18,18 0 0 1 42,50L22,50A18,18 0 0 1 22,14Z",
            32f, 31f, -14f,
        ),
        "tri" to Shape(
            "M23.8,13A9.5,9.5 0 0 1 40.2,13L57.6,42.7A9.5,9.5 0 0 1 49.4,57L14.6,57A9.5,9.5 0 0 1 6.4,42.7Z",
            32f, 40f, -10f,
        ),
        "house" to Shape(
            "M27,7.2A8.5,8.5 0 0 1 37,7.2L55.5,20.7A8.5,8.5 0 0 1 58.7,29.5L53.5,51.9A8.5,8.5 0 0 1 45.2,58.5" +
                "L18.8,58.5A8.5,8.5 0 0 1 10.5,51.9L5.3,29.5A8.5,8.5 0 0 1 8.5,20.7Z",
            32f, 35f, 8f,
        ),
        "burst" to Shape(
            "M26.5,6.9A6.5,6.5 0 0 1 37.5,6.9L41.6,13.3A9,9 0 0 0 46.8,17.1L54.1,19.1A6.5,6.5 0 0 1 57.5,29.4" +
                "L52.7,35.3A9,9 0 0 0 50.7,41.5L51.1,49.1A6.5,6.5 0 0 1 42.3,55.5L35.2,52.8A9,9 0 0 0 28.8,52.8" +
                "L21.7,55.5A6.5,6.5 0 0 1 12.9,49.1L13.3,41.5A9,9 0 0 0 11.3,35.3L6.5,29.4A6.5,6.5 0 0 1 9.9,19.1" +
                "L17.2,17.1A9,9 0 0 0 22.4,13.3Z",
            32f, 33f, -12f,
        ),
        "hex" to Shape(
            "M28,3.8A8,8 0 0 1 36,3.8L54.4,14.4A8,8 0 0 1 58.4,21.4L58.4,42.6A8,8 0 0 1 54.4,49.6L36,60.2" +
                "A8,8 0 0 1 28,60.2L9.6,49.6A8,8 0 0 1 5.6,42.6L5.6,21.4A8,8 0 0 1 9.6,14.4Z",
            32f, 32f, 10f,
        ),
        "flake" to Shape(
            "M32,18A14,14 0 1 1 32,46A14,14 0 1 1 32,18ZM28.6,24L28.6,6A3.4,3.4 0 0 1 35.4,6L35.4,24" +
                "A3.4,3.4 0 0 1 28.6,24ZM30,13.5L37.2,6.5A2.8,2.8 0 0 1 41.2,10.5L34,17.5A2.8,2.8 0 0 1 30,13.5Z" +
                "M30,17.5L22.8,10.5A2.8,2.8 0 0 1 26.8,6.5L34,13.5A2.8,2.8 0 0 1 30,17.5ZM37.2,25.1L52.8,16.1" +
                "A3.4,3.4 0 0 1 56.2,21.9L40.6,30.9A3.4,3.4 0 0 1 37.2,25.1ZM47.1,21.1L56.7,23.8" +
                "A2.8,2.8 0 0 1 55.2,29.2L45.5,26.4A2.8,2.8 0 0 1 47.1,21.1ZM43.6,23.1L46,13.3" +
                "A2.8,2.8 0 0 1 51.5,14.7L49,24.4A2.8,2.8 0 0 1 43.6,23.1ZM40.6,33.1L56.2,42.1" +
                "A3.4,3.4 0 0 1 52.8,47.9L37.2,38.9A3.4,3.4 0 0 1 40.6,33.1ZM49,39.6L51.5,49.3A2.8,2.8 0 0 1 46,50.7" +
                "L43.6,40.9A2.8,2.8 0 0 1 49,39.6ZM45.5,37.6L55.2,34.8A2.8,2.8 0 0 1 56.7,40.2L47.1,42.9" +
                "A2.8,2.8 0 0 1 45.5,37.6ZM35.4,40L35.4,58A3.4,3.4 0 0 1 28.6,58L28.6,40A3.4,3.4 0 0 1 35.4,40Z" +
                "M34,50.5L26.8,57.5A2.8,2.8 0 0 1 22.8,53.5L30,46.5A2.8,2.8 0 0 1 34,50.5ZM34,46.5L41.2,53.5" +
                "A2.8,2.8 0 0 1 37.2,57.5L30,50.5A2.8,2.8 0 0 1 34,46.5ZM26.8,38.9L11.2,47.9A3.4,3.4 0 0 1 7.8,42.1" +
                "L23.4,33.1A3.4,3.4 0 0 1 26.8,38.9ZM16.9,42.9L7.3,40.2A2.8,2.8 0 0 1 8.8,34.8L18.5,37.6" +
                "A2.8,2.8 0 0 1 16.9,42.9ZM20.4,40.9L18,50.7A2.8,2.8 0 0 1 12.5,49.3L15,39.6A2.8,2.8 0 0 1 20.4,40.9Z" +
                "M23.4,30.9L7.8,21.9A3.4,3.4 0 0 1 11.2,16.1L26.8,25.1A3.4,3.4 0 0 1 23.4,30.9ZM15,24.4L12.5,14.7" +
                "A2.8,2.8 0 0 1 18,13.3L20.4,23.1A2.8,2.8 0 0 1 15,24.4ZM18.5,26.4L8.8,29.2A2.8,2.8 0 0 1 7.3,23.8" +
                "L16.9,21.1A2.8,2.8 0 0 1 18.5,26.4Z",
            32f, 32f, 0f,
        ),
    )

    val COLORS: Map<String, Int> = linkedMapOf(
        "white" to 0xFFFFFFFF.toInt(),
        "earth" to 0xFFA8764C.toInt(),
        "coral" to 0xFFFF4257.toInt(),
        "orange" to 0xFFFF7219.toInt(),
        "amber" to 0xFFFFA51F.toInt(),
        "emerald" to 0xFF12C974.toInt(),
        "teal" to 0xFF0FBFAB.toInt(),
        "blue" to 0xFF2F93FF.toInt(),
        "violet" to 0xFF9A6CFF.toInt(),
        "pink" to 0xFFFF4BA3.toInt(),
        "slate" to 0xFF868C96.toInt(),
    )

    private val shapeNames = SHAPES.keys.toList()
    private val colorNames = COLORS.keys.toList()

    /** What the server says a bot looks like, or, from one older than characters, what [slug] gives (bot.Look). */
    fun lookOf(shape: String, color: String, slug: String): Look {
        val n = BotAvatarRenderer.slugHash(slug)
        return Look(
            shape = shape.takeIf { it in SHAPES } ?: shapeNames[(n % shapeNames.size).toInt()],
            color = color.takeIf { it in COLORS } ?: colorNames[1 + ((n / shapeNames.size) % (colorNames.size - 2)).toInt()],
        )
    }
}
