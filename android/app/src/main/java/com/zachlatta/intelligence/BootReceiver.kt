package com.zachlatta.intelligence

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.util.Log

/**
 * Starts the notification service again after the two events that stop it without the user asking:
 * a reboot, and an update of this app (Android kills the old version's process).
 */
class BootReceiver(
    private val logRefusal: (String, Throwable) -> Unit = { message, e -> Log.w("BootReceiver", message, e) },
) : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val action = intent.action
        if (action != Intent.ACTION_BOOT_COMPLETED && action != Intent.ACTION_MY_PACKAGE_REPLACED) return
        try {
            NotificationStreamService.start(context)
        } catch (e: SecurityException) {
            logRefusal("Unable to start notification service after $action", e)
        } catch (e: IllegalStateException) {
            // Includes ForegroundServiceStartNotAllowedException (Android 12+).
            logRefusal("Unable to start notification service after $action", e)
        }
    }
}
