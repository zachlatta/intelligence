plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.zachlatta.intelligence"
    compileSdk = 36

    defaultConfig {
        applicationId = "com.zachlatta.intelligence"
        minSdk = 30
        targetSdk = 36
        versionCode = 12
        versionName = "1.11"
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
    }

    buildFeatures {
        buildConfig = true
    }

    flavorDimensions += "surface"
    productFlavors {
        create("full") {
            dimension = "surface"
            applicationId = "com.zachlatta.intelligence"
            buildConfigField("String", "START_PATH", "\"\"")
            buildConfigField("boolean", "BOTS_ONLY", "false")
        }
        create("bots") {
            dimension = "surface"
            applicationId = "com.zachlatta.intelligence.bots"
            buildConfigField("String", "START_PATH", "\"/bots\"")
            buildConfigField("boolean", "BOTS_ONLY", "true")
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            // Release signing is configured via environment variables when desired; never commit keystores.
            val ksPath = System.getenv("INTELLIGENCE_KEYSTORE_PATH")
            if (!ksPath.isNullOrBlank()) {
                signingConfig = signingConfigs.create("release") {
                    storeFile = file(ksPath)
                    storePassword = System.getenv("INTELLIGENCE_KEYSTORE_PASSWORD") ?: ""
                    keyAlias = System.getenv("INTELLIGENCE_KEY_ALIAS") ?: ""
                    keyPassword = System.getenv("INTELLIGENCE_KEY_PASSWORD") ?: ""
                }
            }
        }
        debug {
            isDebuggable = true
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    testOptions {
        // Lets local tests subclass Context and Intent instead of throwing from android.jar's stubs.
        unitTests.isReturnDefaultValues = true
        // Robolectric builds the app's real screens and windows from its resources.
        unitTests.isIncludeAndroidResources = true
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("androidx.webkit:webkit:1.12.1")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")

    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")
    testImplementation("org.robolectric:robolectric:4.14.1")
}

tasks.register("testDebugUnitTest") {
    group = "verification"
    description = "Run unit tests for all debug product flavors (full and bots)."
    dependsOn("testFullDebugUnitTest", "testBotsDebugUnitTest")
}
