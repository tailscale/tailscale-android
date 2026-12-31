import java.util.Collections
import java.util.Properties
import java.util.zip.ZipFile
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
  alias(libs.plugins.android.application)
  alias(libs.plugins.kotlin.serialization)
  alias(libs.plugins.kotlin.compose)
  alias(libs.plugins.ktfmt)
}

repositories {
  google()
  mavenCentral()
}

kotlin { compilerOptions { jvmTarget = JvmTarget.JVM_17 } }

android {
  ndkVersion = "23.1.7779620"
  compileSdk = providers.gradleProperty("androidCompileSdk").get().toInt()

  defaultConfig {
    minSdk = 26
    targetSdk = providers.gradleProperty("androidApiLevel").get().toInt()

    versionCode = computeVersionCode()
    versionName = getVersionProperty("VERSION_LONG")
    testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"

    buildConfigField(
        "boolean",
        "USE_GOOGLE_DNS_FALLBACK",
        getLocalProperty("tailscale.useGoogleDnsFallback", "true"),
    )
  }

  compileOptions {
    sourceCompatibility = JavaVersion.VERSION_17
    targetCompatibility = JavaVersion.VERSION_17
  }

  lint { warningsAsErrors = true }

  buildFeatures {
    buildConfig = true
    compose = true
  }

  flavorDimensions += "version"
  namespace = "com.tailscale.ipn"

  buildTypes {
    debug { manifestPlaceholders["leanbackRequired"] = isTV() }

    release {
      manifestPlaceholders["leanbackRequired"] = isTV()
      isMinifyEnabled = true
      isShrinkResources = true

      proguardFiles(
          getDefaultProguardFile("proguard-android-optimize.txt"),
          "proguard-rules.pro",
      )
    }
  }

  // Emit one standalone APK per ABI bundled in libtailscale.aar, plus the
  // universal APK, so a single-arch build can be side-loaded (e.g. an
  // armeabi-v7a-only APK for a 32-bit device) instead of the ~100 MB fat
  // APK carrying every ABI's libgojni.so. The ABI list comes from the AAR
  // itself: building the AAR for a single arch (GOMOBILE_TARGET=android/amd64
  // for the x86_64 CI emulator) yields only that arch's split, never an
  // empty split that would install but crash with UnsatisfiedLinkError.
  // Release AABs are unaffected; bundletool splits those per ABI itself.
  splits {
    abi {
      isEnable = true
      reset()
      include(*libtailscaleAbis().toTypedArray())
      isUniversalApk = true
    }
  }
}

dependencies {
  // Android dependencies.
  implementation(libs.androidx.fragment)
  implementation(libs.androidx.core)
  implementation(libs.androidx.coreKtx)
  implementation(libs.androidx.browser)
  implementation(libs.androidx.security.crypto)
  implementation(libs.androidx.work.runtime)
  implementation(libs.androidx.work.runtimeKtx)

  // Kotlin dependencies.
  implementation(libs.kotlinx.serialization.json)
  implementation(libs.kotlinx.coroutines.core)
  runtimeOnly(libs.kotlinx.coroutines.android)
  implementation(libs.kotlin.stdlib)
  implementation(libs.kotlin.reflect)

  // Compose dependencies.
  implementation(platform(libs.androidx.compose.bom))
  implementation(libs.androidx.compose.material3)
  implementation(libs.androidx.compose.material.icons)
  implementation(libs.androidx.compose.ui)
  debugImplementation(libs.androidx.compose.ui.tooling)
  implementation(libs.androidx.compose.ui.toolingPreview)
  implementation(libs.androidx.lifecycle.viewmodel.ktx)
  implementation(libs.androidx.lifecycle.runtime.compose)
  implementation(libs.androidx.activity.compose)
  implementation(libs.androidx.core.splashscreen)
  implementation(libs.androidx.compose.animation)

  // Navigation dependencies.
  implementation(libs.androidx.navigation.compose)
  implementation(libs.androidx.navigation.ui)

  // Supporting libraries.
  implementation(libs.coil.compose)
  implementation(libs.coil.network.okhttp)
  implementation(libs.zxing.core)
  implementation(libs.vico.compose)
  implementation(libs.vico.composeM3)

  // Tailscale dependencies.
  implementation(files("libs/libtailscale.aar"))

  // Integration tests.
  androidTestImplementation(platform(libs.androidx.compose.bom))
  androidTestImplementation(libs.androidx.test.runner)
  androidTestImplementation(libs.androidx.test.ext.junit)
  androidTestImplementation(libs.androidx.test.ext.junitKtx)
  androidTestImplementation(libs.androidx.test.espresso.core)
  androidTestImplementation(libs.androidx.test.uiautomator)
  androidTestImplementation(libs.junit)

  // Unit tests.
  testImplementation(libs.junit)
  testImplementation(libs.mockito.core)
  testImplementation(libs.mockito.kotlin)
  testImplementation(libs.kotlinx.coroutines.test)
}

// ABIs present in the gomobile AAR (jni/<abi>/libgojni.so), in gomobile's
// -target android order. Falls back to all four when the AAR has not been
// built yet (e.g. Kotlin-only iteration in Android Studio).
fun libtailscaleAbis(): List<String> {
  val known = listOf("armeabi-v7a", "arm64-v8a", "x86", "x86_64")
  val aar = project.file("libs/libtailscale.aar")
  if (!aar.exists()) {
    return known
  }
  val found = mutableSetOf<String>()
  ZipFile(aar).use { zip ->
    for (entry in Collections.list(zip.entries())) {
      val parts = entry.name.split("/")
      if (parts.size >= 3 && parts[0] == "jni" && parts[1] in known) {
        found.add(parts[1])
      }
    }
  }
  return if (found.isEmpty()) known else known.filter { it in found }
}

fun getLocalProperty(key: String, defaultValue: String): String {
  return try {
    val properties = Properties()
    project.file("local.properties").inputStream().use(properties::load)
    properties.getProperty(key) ?: defaultValue
  } catch (_: Throwable) {
    defaultValue
  }
}

fun getVersionProperty(key: String): String {
  val versionProperties = Properties()
  project.file("../tailscale.version").inputStream().use(versionProperties::load)

  return versionProperties.getProperty(key).replace(Regex("^\"|\"$"), "")
}

fun computeVersionCode(): Int {
  val baseProperty = project.findProperty("VERSION_CODE_BASE")

  val base = baseProperty?.toString()?.toLong() ?: ((System.currentTimeMillis() / 60_000L) * 10L)

  val platform = if (isTV()) 1 else 0
  return (base + platform).toInt()
}

fun isTV(): Boolean {
  return project.findProperty("PLATFORM")?.toString() == "tv"
}
