# Intelligence Android App

Minimal native Kotlin Android wrapper for Intelligence: a full-screen, edge-to-edge WebView with microphone dictation, file uploads and downloads, and background SSE notifications.

## Product flavors

Two `surface` product flavors can be installed side-by-side on the same device:

- **`full`** (`com.zachlatta.intelligence`, app name **Intelligence**): opens the full Intelligence app (`/`), notifies on all events (workflow asks, bot replies/alerts, etc.), and defaults to suppressing Android browser Web Push while connected.
- **`bots`** (`com.zachlatta.intelligence.bots`, app name **Bots**): dedicated full-screen app for `/bots` with its own launcher icon, canvas-matched light/dark launch surface (`#FFFFFF` / `#070809`), SSE notifications for bot replies/alerts (`bot_alert`, `bot_reply`, `bot_routine_paused`, or `/bots` URLs) plus owner workflow asks and failures (`workflow_ask`, `workflow_failed`), dedicated alarm/quiet channels for urgent and emergency notices, and browser Web Push suppression off by default.

## How it works

- **WebView**: `MainActivity` loads your Intelligence server in an Android WebView with `RECORD_AUDIO` bridged to `WebChromeClient.onPermissionRequest` (`RESOURCE_AUDIO_CAPTURE`) so AssemblyAI dictation works. Long-press the launcher icon for **Settings** (server URL, permissions, stream reconnect).
- **Files**: `<input type="file">` opens the system picker (photos and files, honouring `accept` and `multiple`), and `<a download>` links save to Downloads, including `blob:` links.
- **While the server restarts (since v12 / 1.11, which needs a server that already sends `X-Intelligence-App` on every answer)**: A page of yours that did not load because the server is away is covered by a screen that opens it once it is back, with **Try again** and **Back** (`RestartScreen`, `RestartPolicy`).
- **Haptics**: `WebViewConfigurator` registers a same-origin, main-frame-only `WebMessageListener` (`IntelligenceHaptics`) backed by `Haptics.kt`. The `/bots` UI posts a cue name from a fixed list (`tick`, `confirm`, `reject`, `long_press`); unknown names, foreign origins, and iframes (including MCP App cards) are ignored. Cues map to `HapticFeedbackConstants` by SDK level (`SEGMENT_TICK` on Android 14+ / `CLOCK_TICK` on Android 11–13 for `tick`; `CONFIRM`, `REJECT`, `LONG_PRESS`) and play through `View.performHapticFeedback`, which honours the system touch-feedback setting (`haptic_feedback_enabled`) and requires no `VIBRATE` permission.
- **Background SSE stream (no Firebase)**: Once signed in, `NotificationStreamService` runs as a `remoteMessaging` foreground service and connects to `GET /api/notifications/stream` using the WebView's `intelligence_session` cookie, with `Last-Event-ID` resume and exponential backoff. One stream is open at a time (`StreamRuns`): a new one is opened in its place by **Reconnect** in Settings and by saving another server or another choice of push suppression, not by saving other settings or opening the app, and the one before changes nothing more, not even with a notice it was reading.
- **After a reboot or an app update**: Both stop the service and clear posted notifications, so `BootReceiver` restores waiting unread notices silently (without sound or vibration, obeying the one-bubble rule), re-schedules any overnight morning alarm, deletes the legacy `intelligence_urgent` channel, and starts the service again on `BOOT_COMPLETED` and `MY_PACKAGE_REPLACED` (catching refused starts in both `BootReceiver` and `NotificationStreamService.onCreate`). On a phone with a screen lock, Android sends `BOOT_COMPLETED` only after the first unlock, so nothing arrives or sounds between a restart and that unlock. After every app update the stream also connects once with `replayUnread=true`, so the server sends what the phone does not hold itself via `event: unread_replay` and the app shows it silently (also following the one-bubble rule without ringing). In quiet time an urgent one of these also waits for the sound at its end, but only if it was sent since that quiet time began, or if its send time is unknown: an older one never sounds. The night and a "Quiet for" that meet count as one quiet time. Only unread bot notices come back: of the past 7 days, the latest notice of each bot at each level, and at most 30 of those, emergencies first, then urgent ones, then the others, the newest of each (Android 11 itself shows at most 25 notifications of one app). Notices about runs (failed runs, asks and sign-offs) and platform notices (host, gateway) are not replayed: the server keeps no read state for them, so old ones would come back after every update. Those the phone still holds unread are restored from its own store, and what waits on the owner is under Needs you in the app. `TIMEZONE_CHANGED` and `TIME_SET` recalculate the overnight wake alarm (or fire it immediately if the new zone is already daytime). An app that was force-stopped, or never opened, stays off until it is opened: Android sends it no broadcast.
- **Notification levels and channels (v7 / 1.6)**:
  - **Normal (`low` / `normal`)**: posted to `intelligence_conversations` (never any urgent/emergency channel). Suppressed when that conversation is already on screen (in `MainActivity` or an expanded bubble). During quiet hours (and "Quiet for") they arrive without sound or vibration, whatever the phone's own settings are, so at night only an emergency sounds; they do not sound later either.
  - **Urgent (`urgency = "urgent"`, no `alertLevel`)**:
    - **By day** (outside quiet hours in the phone's current time zone): posted to `intelligence_urgent_alarm` (`Urgent Alerts (Alarm)`), and `AlarmRinger` plays the phone's default alarm tone and vibrates on the alarm stream (`AudioAttributes.USAGE_ALARM`), so it sounds even when the ringer is on vibrate or silent. It loops for **25 seconds** and then silences itself while keeping the notification (and its bubble) visible, and stops immediately if any of the sounding notices is opened or swiped away. Repeats of the same alert do not ring again while it waits. Old urgent notices delivered late after the phone was offline are coalesced into one alarm with the local sent time of each.
    - **By night** (default **23:00–08:00** in the phone's current time zone; editable in app **Settings**): posted silently to `intelligence_urgent_silent` (`Urgent Alerts (Quiet Hours)`) with no sound and no vibration, and an exact alarm (`USE_EXACT_ALARM`, auto-granted on Android 13+; `SCHEDULE_EXACT_ALARM` on Android 12) is set with `setExactAndAllowWhileIdle` for the end of quiet hours, so it works while the phone sleeps in Doze. It is not an alarm-clock alarm, which would show as the phone's next alarm and could end a Do Not Disturb schedule. If any overnight urgent notices are still unread at 8:00 AM, one alarm sounds for all of them together (listing each notice's sent time). Opening it, swiping it away, or reading its message on another device before 8:00 AM cancels the morning sound. The server names the notices that were read (`event: conversation_read` with `eventIds`, from the `notification_event_reads` view), so reading one of a bot's chats leaves a newer notice in another chat waiting. The server keeps one read position per bot, not one per chat, so reading a newer message in one chat also clears an older notice in another. A notice already read elsewhere while the phone was offline does not sound when it arrives late, but a phone that is offline at 8:00 AM cannot know of a read elsewhere and sounds.
  - **Emergency (`urgency = "urgent"` + `alertLevel = "emergency"`)**: posted to `intelligence_emergency_alarm` (`Emergency Alerts`, alarm stream + vibration, 25 s) day **and** night, even when that chat or its bubble is currently open on screen. A new one with the same words sounds again; only the same event does not. Within its 25 seconds only a person stops it: by opening its notice or shortcut, swiping the notice away, opening its bubble, touching that bot's chat in a bubble, or bringing that chat to the front in the app (back from another app, or by choosing it in the page or with Back). Nothing else does: not a page that loads, redirects, reloads or is rebuilt after its renderer crashed, not a touch that opened something else, not a rotation or a new theme, not a reconnect, not the screen turning on, not another bot's chat, and not being read, because an open chat marks messages read as they arrive. A bot's document (`/bots/<slug>/pages/<name>`) is not its chat. In detail:
    - **Choices in the page** need two things. A small script that runs before the page's own (`PageSelections`) says where a person's click or key leads, and which one it was: a tap or a key, where on the page and when. And Android itself must have seen that very one in the page (`PersonInputs`; a scroll is none): the same kind, about the same place, within a quarter of a second, and not over 2 seconds ago. It is then used up. So what a script in the page makes up counts for nothing, and a word that comes late never counts for a later tap. The page it leads to may take any time to come. A link activated by a screen reader or by the on-screen keyboard's Enter is not seen as a tap or key.
    - **A bubble** that is made new was opened by a person. One that comes back was perhaps only covered, and Android's marks on its notice do not tell, so it never stops the alarm by coming back. Any touch in the bot's chat in it does.
    - **The app's window** counts as brought back when a person had left it for another app. Otherwise (after unlocking with the chat already in front, a dialog or a call) the alarm goes on until the first touch in the chat.
    - **Other apps** can start `MainActivity`, also with a notice's data, so that never stops an alarm; tapping the app's own icon looks the same to it, and the first touch in the chat then stops it. The app's notices and shortcuts use `.NoticeOpen`, a name for the same activity that the manifest does not export, so Android refuses it to other apps, also after a restart.
    - **When it was done** counts, by the phone's uptime, against the time the sound really began. For touches, taps and keys in the page that is Android's own time of that very one; for the rest, when Android told the app. What came before the sound does not stop it, not even a tap on or swipe of its own notice, which is then shown again.
    - What sounds is remembered apart from the list of waiting notices, which holds 50 and may have no room for it.

    Only bots explicitly permitted by the owner can send emergency notices. Older app version 3 ignores `alertLevel` and reads `urgency = "urgent"`, so emergency notices still arrive as urgent there.
  - **Quiet for 1, 2 or 4 hours (Bots app, v9 / 1.8)**: Long-press the Bots icon, open **Settings** and tap **Quiet for…** below the quiet hours. The change takes effect immediately. The row (`QuietForRow`) shows the end time on the phone's clock, and **End now** ends it with one tap. Urgent and ordinary notices then arrive without sound or vibration; emergencies ring as always. It is the night's mechanism with an end the owner chose: `QuietWindow.soundsAgainAt` gives the one time notices sound again, and the same exact alarm sounds once then for all urgent notices still unread. An end in the night waits for the end of the night. Ended by a tap, nothing sounds, then or later: the phone is in the owner's hand, the notices stay unread in the shade and the app says how many came and that they will not ring later (in the night they still wait for the morning, and it says when they sound). An urgent notice that sounds when quiet time starts stops, and does not sound again at the end. `QuietFor` stores the end as a time of day and as uptime, and how long before it the quiet time began, so it survives a restart, an update and the app being killed, and two hours stay two hours when the zone changes or the clock is set. No permission is added.
  - **Bot conversation bubbles (since v5 / 1.4)**: Bot notices (`bot-*`) publish a long-lived conversation shortcut with each bot's name and `/bots`-matched picture (since v8 / 1.7 its character, from `avatarShape` and `avatarColor`, or the one its slug gives with an older server, rendered as an adaptive icon by `BotAvatarRenderer` from `Mascot`) and float as Android bubbles (`BubbleActivity`), one per bot, with the full authenticated chat WebView inside (typing, sending, attachments, voice dictation, haptics, approval cards, light/dark themes, renderer crash recovery, and IME/inset handling). Bubbles change how a notice looks, never whether or when it sounds. Ordinary, urgent, and emergency notices of a bot share one conversation and at most one bubble while keeping separate channels and notification IDs, so an ordinary or urgent message never replaces, silences, or hides an unread higher-level alert. Visibility is tracked per window (collapsed bubbles never count as on screen). Reading a chat in either the app or a bubble clears its notices and stops their alarm, an emergency's only as described above (preserving an open bubble's own host notification until collapsed); dismissing a bubble stops only that bubble, not later notices or unread shade alerts. Non-bot notices (such as `workflow_ask`, `workflow_failed`, and host alerts) stay standard `BigTextStyle` notifications with their action buttons (such as Retry) opening `MainActivity`. When Android has bubbles turned off for the phone, app, or chat, standard notifications work unchanged, and **Settings** shows one line that opens Android's bubble settings page directly (`ACTION_APP_NOTIFICATION_BUBBLE_SETTINGS`). No additional permissions are required beyond v4.
  - **Why the app plays the sound**: The alarm channels are silent and `AlarmRinger` makes the sound and vibration (the ordinary `VIBRATE` permission). Android would drop a channel's own sound when it groups an app's waiting notices, and leave out its vibration with the ringer on silent. All notices are in one group (`intelligence_notices`) with a silent summary, so the group itself makes no sound either. Turning a channel or the app's notifications off in Android's settings turns its alarm off too.
  - **Do Not Disturb & volume**: The app never requests `ACCESS_NOTIFICATION_POLICY`, never sets `setBypassDnd(true)`, and never changes Do Not Disturb rules, ringer mode, or alarm volume. Do Not Disturb set to total silence, or to a mode that blocks alarms, blocks these sounds, and with the alarm volume at zero there is no sound.
  - **Legacy channel and shortcut cleanup**: `ConversationNotifier.ensureChannels()` deletes the v3 channel `intelligence_urgent` so Android Settings shows only the current channels, and `pruneLegacyShortcuts()` clears retired non-bot shortcuts while keeping active `bot-*` conversation shortcuts and the static Settings shortcut.
- **Notifications**: Tapping a notification opens that run (`/workflow-runs/<id>`) or bot chat (`/bots/<slug>`) in `MainActivity` and immediately stops any active alarm. A notice with buttons (Retry on a workflow run that failed before any agent started) shows them; tapping Retry opens the app, which POSTs the run's retry route (`/api/workflow-runs/<id>/retry`) with the WebView's session cookie and opens the new run, or the failed run if the retry was refused.
- **Other sites**: a link to any other site opens the phone's browser, with one exception: PDW's sign-in page (`PDWSignIn.kt`), which has to come back to the app. The server's own page names PDW's origin over the `IntelligenceSignIn` bridge and waits to hear it back; then that exact origin's `/oauth/authorize`, as the page of the whole window, stays in the app and in a bubble. Nothing about PDW is built into the app.
- **No duplicate notifications**: While an Android app's SSE stream is connected with `suppressPhoneWebPush=true`, the server suppresses Android browser Web Push subscriptions for the same account while leaving desktop and iPhone Web Push untouched. If the app disconnects, Android browser Web Push resumes automatically.
- **The service's own notification** (`intelligence_service`, `ServiceNotice.kt`): silent, at the bottom of the shade. It is posted again only when it says something new to the owner: connected, offline (after 5 minutes without the stream) or what they must do (sign in, set the server URL). The ordinary reconnects after a deploy or a change of network post nothing; Settings shows every step. The channel is made with `IMPORTANCE_MIN`, which Android raises to `LOW` for a foreground service. It would do the same to a channel with a new id, so the id is not versioned; `LOW` neither sounds nor pops up.

## Build

Requires JDK 17 and an Android SDK (`ANDROID_HOME`) with platform 36.

Build and test both flavors:

```sh
cd android
./gradlew --no-daemon testDebugUnitTest assembleDebug
```

The tests of the app's own windows and screens (`EmergencyStopTest`, `ScreensTest`) run on Robolectric, without a phone or emulator. Their first run downloads Robolectric's Android files.

Or build a single flavor:

```sh
cd android
./gradlew --no-daemon assembleFullDebug
./gradlew --no-daemon assembleBotsDebug
```

Debug builds use Android's local debug keystore (`~/.android/debug.keystore`) and never commit signing keys or server URLs. Optional release signing reads `INTELLIGENCE_KEYSTORE_PATH`, `INTELLIGENCE_KEYSTORE_PASSWORD`, `INTELLIGENCE_KEY_ALIAS`, and `INTELLIGENCE_KEY_PASSWORD` from the environment.

To keep build outputs outside `android/` (for example in `.factory-scratch/`):

```sh
./gradlew -p android --no-daemon \
  --project-cache-dir .factory-scratch/gradle-cache \
  -PbuildRoot=../.factory-scratch/android-build \
  testDebugUnitTest assembleDebug
```

The debug APKs are:

- **Full (`com.zachlatta.intelligence`)**:
  - `app/build/outputs/apk/full/debug/app-full-debug.apk`
  - or `.factory-scratch/android-build/app/outputs/apk/full/debug/app-full-debug.apk` with `-PbuildRoot`
- **Bots (`com.zachlatta.intelligence.bots`)**:
  - `app/build/outputs/apk/bots/debug/app-bots-debug.apk`
  - or `.factory-scratch/android-build/app/outputs/apk/bots/debug/app-bots-debug.apk` with `-PbuildRoot`

Install either or both side-by-side over an existing debug build:

```sh
adb install -r app/build/outputs/apk/full/debug/app-full-debug.apk
adb install -r app/build/outputs/apk/bots/debug/app-bots-debug.apk
```

Or directly on the phone:

```sh
pm install -r /path/to/app-full-debug.apk
pm install -r /path/to/app-bots-debug.apk
```
