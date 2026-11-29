plugins {
    id("com.android.application") version "8.8.2" apply false
    id("org.jetbrains.kotlin.android") version "2.0.21" apply false
}

val buildRootProp = providers.gradleProperty("buildRoot").orNull
if (!buildRootProp.isNullOrBlank()) {
    val rootOut = layout.projectDirectory.dir(buildRootProp)
    layout.buildDirectory.set(rootOut.dir("root"))
    subprojects {
        layout.buildDirectory.set(rootOut.dir(project.name))
    }
}
