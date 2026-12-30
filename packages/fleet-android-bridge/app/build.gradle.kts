plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

if (file("google-services.json").exists()) {
    apply(plugin = "com.google.gms.google-services")
}

android {
    namespace = "cc.ginfo.fleet.bridge"
    compileSdk = 35

    defaultConfig {
        applicationId = "cc.ginfo.fleet.bridge"
        minSdk = 30
        targetSdk = 35
        versionCode = System.getenv("FLEET_ANDROID_VERSION_CODE")?.toInt() ?: 2
        versionName = System.getenv("FLEET_ANDROID_VERSION_NAME") ?: "0.2.0"
    }

    signingConfigs {
        create("release") {
            val ksPath = System.getenv("ANDROID_KEYSTORE_PATH")
            if (!ksPath.isNullOrBlank() && file(ksPath).exists()) {
                storeFile = file(ksPath)
                storePassword = System.getenv("ANDROID_KEYSTORE_PASS") ?: "fleetbridge-local"
                keyAlias = System.getenv("ANDROID_KEY_ALIAS") ?: "fleetbridge"
                keyPassword = System.getenv("ANDROID_KEY_PASS") ?: storePassword
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
            val rel = signingConfigs.getByName("release")
            if (rel.storeFile != null) {
                signingConfig = rel
            }
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    // The built-in agent (libfleet.so) is exec'd, not loaded: it must exist
    // as a file in nativeLibraryDir, so native libs are extracted on install.
    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
    }
}

// Cross-compile the Go agent into src/main/jniLibs before each build. Without
// a Go toolchain the step is skipped and the app ships without the built-in
// agent (Termux still works).
val buildFleetAgentLib by tasks.registering(Exec::class) {
    workingDir = rootProject.projectDir
    commandLine("sh", "build-agent-lib.sh")
    isIgnoreExitValue = false
}
tasks.named("preBuild") { dependsOn(buildFleetAgentLib) }

dependencies {
    implementation("com.google.firebase:firebase-messaging:24.1.0")
}
