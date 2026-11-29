package com.zachlatta.intelligence

import android.app.ForegroundServiceStartNotAllowedException
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.os.Build
import android.util.Log

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action == Intent.ACTION_BOOT_COMPLETED) {
            try {
                NotificationStreamService.start(context)
            } catch (e: SecurityException) {
                Log.w("BootReceiver", "Unable to start notification service at boot", e)
            } catch (e: IllegalStateException) {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && e is ForegroundServiceStartNotAllowedException) {
                    Log.w("BootReceiver", "Foreground service start not allowed at boot", e)
                } else {
                    Log.w("BootReceiver", "Unable to start notification service at boot", e)
                }
            }
        }
    }
}
