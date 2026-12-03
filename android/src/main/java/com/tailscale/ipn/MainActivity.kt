// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn

import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.content.RestrictionsManager
import android.content.pm.ActivityInfo
import android.content.pm.PackageManager
import android.content.res.Configuration.SCREENLAYOUT_SIZE_LARGE
import android.content.res.Configuration.SCREENLAYOUT_SIZE_MASK
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Process
import android.provider.Settings
import android.view.WindowManager
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.ActivityResultLauncher
import androidx.activity.result.contract.ActivityResultContract
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.viewModels
import androidx.annotation.RequiresApi
import androidx.browser.customtabs.CustomTabsIntent
import androidx.compose.animation.core.LinearOutSlowInEasing
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.slideInHorizontally
import androidx.compose.animation.slideOutHorizontally
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.core.net.toUri
import androidx.core.splashscreen.SplashScreen.Companion.installSplashScreen
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.lifecycleScope
import androidx.lifecycle.repeatOnLifecycle
import androidx.navigation.NavHostController
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import androidx.navigation.toRoute
import com.tailscale.ipn.mdm.MDMSettings
import com.tailscale.ipn.mdm.ShowHide
import com.tailscale.ipn.ui.dataSource.DNSSettingsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.ExitNodePickerDataSourceImpl
import com.tailscale.ipn.ui.dataSource.HealthDataSourceImpl
import com.tailscale.ipn.ui.dataSource.LoginActionsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.LoginQRDataSourceImpl
import com.tailscale.ipn.ui.dataSource.PeerDetailsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.RunExitNodeDataSourceImpl
import com.tailscale.ipn.ui.dataSource.SettingsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.SubnetRoutingDataSourceImpl
import com.tailscale.ipn.ui.dataSource.TailnetLockSetupDataSourceImpl
import com.tailscale.ipn.ui.dataSource.UserSwitcherDataSourceImpl
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.navigation.AboutRoute
import com.tailscale.ipn.ui.navigation.BugReportRoute
import com.tailscale.ipn.ui.navigation.DNSSettingsRoute
import com.tailscale.ipn.ui.navigation.ExitNodesRoute
import com.tailscale.ipn.ui.navigation.HealthRoute
import com.tailscale.ipn.ui.navigation.IntroRoute
import com.tailscale.ipn.ui.navigation.LoginWithAuthKeyRoute
import com.tailscale.ipn.ui.navigation.LoginWithCustomControlRoute
import com.tailscale.ipn.ui.navigation.MDMSettingsRoute
import com.tailscale.ipn.ui.navigation.MainRoute
import com.tailscale.ipn.ui.navigation.ManagedByRoute
import com.tailscale.ipn.ui.navigation.MullvadCountryRoute
import com.tailscale.ipn.ui.navigation.MullvadInfoRoute
import com.tailscale.ipn.ui.navigation.MullvadRoute
import com.tailscale.ipn.ui.navigation.NotificationsRoute
import com.tailscale.ipn.ui.navigation.PeerDetailsRoute
import com.tailscale.ipn.ui.navigation.PermissionsRoute
import com.tailscale.ipn.ui.navigation.RunExitNodeRoute
import com.tailscale.ipn.ui.navigation.SearchRoute
import com.tailscale.ipn.ui.navigation.SettingsRoute
import com.tailscale.ipn.ui.navigation.SplitTunnelingRoute
import com.tailscale.ipn.ui.navigation.SubnetRoutingRoute
import com.tailscale.ipn.ui.navigation.TaildropDirRoute
import com.tailscale.ipn.ui.navigation.TailnetLockRoute
import com.tailscale.ipn.ui.navigation.TailnetsRoute
import com.tailscale.ipn.ui.navigation.UserSwitcherRoute
import com.tailscale.ipn.ui.notifier.Notifier
import com.tailscale.ipn.ui.theme.AppTheme
import com.tailscale.ipn.ui.util.AndroidTVUtil
import com.tailscale.ipn.ui.util.DeepLinkNavigator
import com.tailscale.ipn.ui.util.set
import com.tailscale.ipn.ui.util.universalFit
import com.tailscale.ipn.ui.view.AboutView
import com.tailscale.ipn.ui.view.BugReportView
import com.tailscale.ipn.ui.view.DNSSettingsView
import com.tailscale.ipn.ui.view.ExitNodePickerView
import com.tailscale.ipn.ui.view.HealthView
import com.tailscale.ipn.ui.view.IntroView
import com.tailscale.ipn.ui.view.LoginQRView
import com.tailscale.ipn.ui.view.LoginWithAuthKeyView
import com.tailscale.ipn.ui.view.LoginWithCustomControlURLView
import com.tailscale.ipn.ui.view.MDMSettingsDebugView
import com.tailscale.ipn.ui.view.MainView
import com.tailscale.ipn.ui.view.MainViewNavigation
import com.tailscale.ipn.ui.view.ManagedByView
import com.tailscale.ipn.ui.view.MullvadExitNodePickerListView
import com.tailscale.ipn.ui.view.MullvadExitNodePickerView
import com.tailscale.ipn.ui.view.MullvadInfoView
import com.tailscale.ipn.ui.view.NotificationsView
import com.tailscale.ipn.ui.view.PeerDetailsView
import com.tailscale.ipn.ui.view.PermissionsView
import com.tailscale.ipn.ui.view.PrimaryActionButton
import com.tailscale.ipn.ui.view.RunExitNodeView
import com.tailscale.ipn.ui.view.SearchView
import com.tailscale.ipn.ui.view.SettingsView
import com.tailscale.ipn.ui.view.SplitTunnelAppPickerView
import com.tailscale.ipn.ui.view.SubnetRoutingView
import com.tailscale.ipn.ui.view.TaildropDirView
import com.tailscale.ipn.ui.view.TaildropDirectoryPickerPrompt
import com.tailscale.ipn.ui.view.TailnetLockSetupView
import com.tailscale.ipn.ui.view.TailnetsView
import com.tailscale.ipn.ui.view.UserSwitcherView
import com.tailscale.ipn.ui.viewModel.AppViewModel
import com.tailscale.ipn.ui.viewModel.CustomLoginNav
import com.tailscale.ipn.ui.viewModel.ExitNodePickerNav
import com.tailscale.ipn.ui.viewModel.MainViewModel
import com.tailscale.ipn.ui.viewModel.MainViewModelFactory
import com.tailscale.ipn.ui.viewModel.PermissionsViewModel
import com.tailscale.ipn.ui.viewModel.SettingsNav
import com.tailscale.ipn.ui.viewModel.UserSwitcherNav
import com.tailscale.ipn.util.AppRestarter
import com.tailscale.ipn.util.DebugSettings
import com.tailscale.ipn.util.ShareFileHelper
import com.tailscale.ipn.util.TSLog
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch

class MainActivity : ComponentActivity() {
  private lateinit var navController: NavHostController
  private var openTailnetsOnStart = false
  private lateinit var vpnPermissionLauncher: ActivityResultLauncher<Intent>
  private lateinit var appViewModel: AppViewModel
  private lateinit var viewModel: MainViewModel
  private var deepLinkNavigator: DeepLinkNavigator? = null
  private var pendingDeepLink: Uri? = null

  val permissionsViewModel: PermissionsViewModel by viewModels()

  companion object {
    private const val TAG = "Main Activity"
    private const val START_AT_ROOT = "startAtRoot"
  }

  private inline fun <reified T : Any> backTo(): () -> Unit = {
    navController.popBackStack<T>(inclusive = false)
    Unit
  }

  private fun Context.isLandscapeCapable(): Boolean {
    return (resources.configuration.screenLayout and SCREENLAYOUT_SIZE_MASK) >=
        SCREENLAYOUT_SIZE_LARGE
  }

  // The loginQRCode is used to track whether or not we should be rendering a QR code
  // to the user.  This is used only on TV platforms with no browser in lieu of
  // simply opening the URL.  This should be consumed once it has been handled.
  private val loginQRCode: StateFlow<String?> = MutableStateFlow(null)

  @RequiresApi(Build.VERSION_CODES.TIRAMISU)
  @SuppressLint("SourceLockedOrientationActivity")
  override fun onCreate(savedInstanceState: Bundle?) {
    super.onCreate(savedInstanceState)

    pendingDeepLink = deepLinkUri(intent)

    // grab app to make sure it initializes
    App.get()
    DebugSettings.load(this)
    keepScreenOnWhileVisible()
    if (BuildConfig.EXPERIMENTAL_MULTI_PROFILE) {
      openTailnetsOnStart = intent.getBooleanExtra(AppRestarter.EXTRA_OPEN_TAILNETS, false)
      // After a VPN mode restart, reconnect if the VPN was running before.
      if (AppRestarter.consumeResumeVPN(this)) App.get().startVPN()
    }
    appViewModel = (application as App).getAppScopedViewModel()
    viewModel =
        ViewModelProvider(this, MainViewModelFactory(appViewModel)).get(MainViewModel::class.java)

    val rm = getSystemService(Context.RESTRICTIONS_SERVICE) as RestrictionsManager
    MDMSettings.update(App.get(), rm)
    if (
        MDMSettings.onboardingFlow.flow.value.value == ShowHide.Hide ||
            MDMSettings.authKey.flow.value.value != null
    ) {
      setIntroScreenViewed(true)
    }
    // (jonathan) TODO: Force the app to be portrait on small screens until we have
    // proper landscape layout support
    if (!isLandscapeCapable()) {
      requestedOrientation = ActivityInfo.SCREEN_ORIENTATION_PORTRAIT
    }
    installSplashScreen()
    enableEdgeToEdge()
    vpnPermissionLauncher =
        registerForActivityResult(VpnPermissionContract()) { granted ->
          if (granted) {
            TSLog.d("VpnPermission", "VPN permission granted")
            appViewModel.setVpnPrepared(true)
            App.get().startVPN()
          } else {
            if (isAnotherVpnActive(this)) {
              TSLog.d("VpnPermission", "Another VPN is likely active")
              showOtherVPNConflictDialog()
            } else {
              TSLog.d("VpnPermission", "Permission was denied by the user")
              appViewModel.setVpnPrepared(false)

              AlertDialog.Builder(this)
                  .setTitle(R.string.vpn_permission_needed)
                  .setMessage(R.string.vpn_explainer)
                  .setPositiveButton(R.string.try_again) { _, _ ->
                    viewModel.showVPNPermissionLauncherIfUnauthorized()
                  }
                  .setNegativeButton(R.string.cancel, null)
                  .show()
            }
          }
        }
    viewModel.setVpnPermissionLauncher(vpnPermissionLauncher)
    val directoryPickerLauncher =
        registerForActivityResult(ActivityResultContracts.OpenDocumentTree()) { uri: Uri? ->
          if (uri != null) {
            try {
              // Try to take persistable permissions for both read and write.
              contentResolver.takePersistableUriPermission(
                  uri,
                  Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION,
              )
            } catch (e: SecurityException) {
              TSLog.e("MainActivity", "Failed to persist permissions: $e")
            }
            // Check if write permission is actually granted.
            val writePermission =
                this.checkUriPermission(
                    uri,
                    Process.myPid(),
                    Process.myUid(),
                    Intent.FLAG_GRANT_WRITE_URI_PERMISSION,
                )
            if (writePermission == PackageManager.PERMISSION_GRANTED) {
              TSLog.d("MainActivity", "Write permission granted for $uri")

              lifecycleScope.launch(Dispatchers.IO) {
                try {
                  // Wake any waiting transfer first, so a prefs failure below can't strand it.
                  ShareFileHelper.setUri(uri.toString())
                  TaildropDirectoryStore.saveFileDirectory(uri)
                  permissionsViewModel.refreshCurrentDir()
                } catch (e: Exception) {
                  TSLog.e("MainActivity", "Failed to set Taildrop root: $e")
                }
              }
            } else {
              TSLog.d(
                  "MainActivity",
                  "Write access not granted for $uri. Falling back to internal storage.",
              )
              // Don't save directory URI and fall back to internal storage.
            }
          } else {
            TSLog.d(
                "MainActivity",
                "Taildrop directory not saved. Will fall back to internal storage.",
            )
            // Fall back to internal storage.
          }
        }

    appViewModel.directoryPickerLauncher = directoryPickerLauncher

    setContent {
      var showDialog by remember { mutableStateOf(false) }
      val loginQRDataSource = remember { LoginQRDataSourceImpl() }

      LaunchedEffect(Unit) { appViewModel.triggerDirectoryPicker.collect { showDialog = true } }

      if (showDialog) {
        AppTheme {
          AlertDialog(
              onDismissRequest = {
                showDialog = false
                appViewModel.directoryPickerLauncher?.launch(null)
              },
              title = {
                Text(text = stringResource(id = R.string.taildrop_directory_picker_title))
              },
              text = { TaildropDirectoryPickerPrompt() },
              confirmButton = {
                PrimaryActionButton(
                    onClick = {
                      showDialog = false
                      appViewModel.directoryPickerLauncher?.launch(null)
                    }
                ) {
                  Text(text = stringResource(id = R.string.taildrop_directory_picker_button))
                }
              },
          )
        }
      }

      navController = rememberNavController()

      val introNotYetViewed = remember { isIntroScreenViewedSet() }

      LaunchedEffect(navController) {
        if (openTailnetsOnStart) {
          openTailnetsOnStart = false
          navController.navigate(TailnetsRoute)
        }
        val nav = DeepLinkNavigator(navController)
        deepLinkNavigator = nav
        pendingDeepLink?.let {
          pendingDeepLink = null
          when {
            introNotYetViewed -> TSLog.d(TAG, "Deep link dropped, intro not viewed: $it")
            !nav.handle(it) -> TSLog.d(TAG, "Deep link handler returned false for $it")
          }
        }
      }

      AppTheme {
        Surface(color = MaterialTheme.colorScheme.inverseSurface) { // Background for the letterbox
          Surface(modifier = Modifier.universalFit()) { // Letterbox for AndroidTV
            NavHost(
                navController = navController,
                startDestination = MainRoute,
                enterTransition = {
                  slideInHorizontally(
                      animationSpec = tween(250, easing = LinearOutSlowInEasing),
                      initialOffsetX = { it },
                  ) + fadeIn(animationSpec = tween(500, easing = LinearOutSlowInEasing))
                },
                exitTransition = {
                  slideOutHorizontally(
                      animationSpec = tween(250, easing = LinearOutSlowInEasing),
                      targetOffsetX = { -it },
                  ) + fadeOut(animationSpec = tween(500, easing = LinearOutSlowInEasing))
                },
                popEnterTransition = {
                  slideInHorizontally(
                      animationSpec = tween(250, easing = LinearOutSlowInEasing),
                      initialOffsetX = { -it },
                  ) + fadeIn(animationSpec = tween(500, easing = LinearOutSlowInEasing))
                },
                popExitTransition = {
                  slideOutHorizontally(
                      animationSpec = tween(250, easing = LinearOutSlowInEasing),
                      targetOffsetX = { it },
                  ) + fadeOut(animationSpec = tween(500, easing = LinearOutSlowInEasing))
                },
            ) {
              val mainViewNav =
                  MainViewNavigation(
                      onNavigateToSettings = { navController.navigate(SettingsRoute) },
                      onNavigateToPeerDetails = {
                        navController.navigate(PeerDetailsRoute(it.StableID))
                      },
                      onNavigateToExitNodes = { navController.navigate(ExitNodesRoute) },
                      onNavigateToHealth = { navController.navigate(HealthRoute) },
                      onNavigateToSearch = {
                        viewModel.enableSearchAutoFocus()
                        navController.navigate(SearchRoute)
                      },
                  )
              val settingsNav =
                  SettingsNav(
                      onNavigateToBugReport = { navController.navigate(BugReportRoute) },
                      onNavigateToAbout = { navController.navigate(AboutRoute) },
                      onNavigateToDNSSettings = { navController.navigate(DNSSettingsRoute) },
                      onNavigateToSplitTunneling = { navController.navigate(SplitTunnelingRoute) },
                      onNavigateToTailnetLock = { navController.navigate(TailnetLockRoute) },
                      onNavigateToSubnetRouting = { navController.navigate(SubnetRoutingRoute) },
                      onNavigateToMDMSettings = { navController.navigate(MDMSettingsRoute) },
                      onNavigateToManagedBy = { navController.navigate(ManagedByRoute) },
                      onNavigateToUserSwitcher = { navController.navigate(UserSwitcherRoute) },
                      onNavigateToPermissions = { navController.navigate(PermissionsRoute) },
                      onNavigateToTailnets = { navController.navigate(TailnetsRoute) },
                      onBackToSettings = backTo<SettingsRoute>(),
                      onNavigateBackHome = backTo<MainRoute>(),
                  )
              val exitNodePickerNav =
                  ExitNodePickerNav(
                      onNavigateBackHome = {
                        navController.popBackStack<MainRoute>(inclusive = false)
                      },
                      onNavigateBackToExitNodes = backTo<ExitNodesRoute>(),
                      onNavigateToMullvad = { navController.navigate(MullvadRoute) },
                      onNavigateToMullvadInfo = { navController.navigate(MullvadInfoRoute) },
                      onNavigateBackToMullvad = backTo<MullvadRoute>(),
                      onNavigateToMullvadCountry = {
                        navController.navigate(MullvadCountryRoute(it))
                      },
                      onNavigateToRunAsExitNode = { navController.navigate(RunExitNodeRoute) },
                  )
              val userSwitcherNav =
                  UserSwitcherNav(
                      backToSettings = backTo<SettingsRoute>(),
                      onNavigateHome = backTo<MainRoute>(),
                      onNavigateCustomControl = {
                        navController.navigate(LoginWithCustomControlRoute)
                      },
                      onNavigateToAuthKey = { navController.navigate(LoginWithAuthKeyRoute) },
                  )
              val customLoginNav =
                  CustomLoginNav(
                      onNavigateHome = backTo<MainRoute>(),
                      backToSettings = backTo<UserSwitcherRoute>(),
                  )

              composable<MainRoute>(enterTransition = { fadeIn(animationSpec = tween(150)) }) {
                MainView(
                    loginAtUrl = ::login,
                    navigation = mainViewNav,
                    viewModel = viewModel,
                )
              }
              composable<SearchRoute> {
                val autoFocus = viewModel.autoFocusSearch
                SearchView(
                    viewModel = viewModel,
                    navController = navController,
                    onNavigateBack = { navController.popBackStack() },
                    autoFocus = autoFocus,
                )
              }
              composable<SettingsRoute> {
                val dataSource = remember { SettingsDataSourceImpl() }
                SettingsView(
                    settingsNav = settingsNav,
                    dataSource = dataSource,
                    mainViewModel = viewModel,
                    appViewModel = appViewModel,
                )
              }
              composable<TailnetsRoute> {
                TailnetsView(
                    onNavigateBack = { navController.popBackStack() },
                    onNavigateCustomControl = userSwitcherNav.onNavigateCustomControl,
                    onNavigateToAuthKey = userSwitcherNav.onNavigateToAuthKey,
                )
              }
              composable<ExitNodesRoute> {
                val dataSource = remember { ExitNodePickerDataSourceImpl() }
                ExitNodePickerView(
                    exitNodePickerNav = exitNodePickerNav,
                    dataSource = dataSource,
                )
              }
              composable<HealthRoute> {
                val dataSource = remember { HealthDataSourceImpl() }
                HealthView(
                    backToSettings = backTo<MainRoute>(),
                    dataSource = dataSource,
                )
              }
              composable<MullvadRoute> {
                val dataSource = remember { ExitNodePickerDataSourceImpl() }
                MullvadExitNodePickerListView(
                    exitNodePickerNav = exitNodePickerNav,
                    dataSource = dataSource,
                )
              }
              composable<MullvadInfoRoute> { MullvadInfoView(exitNodePickerNav) }
              composable<MullvadCountryRoute> { entry ->
                val route = entry.toRoute<MullvadCountryRoute>()
                val dataSource = remember { ExitNodePickerDataSourceImpl() }
                MullvadExitNodePickerView(
                    countryCode = route.countryCode,
                    exitNodePickerNav = exitNodePickerNav,
                    dataSource = dataSource,
                )
              }
              composable<RunExitNodeRoute> {
                val dataSource = remember { RunExitNodeDataSourceImpl() }
                RunExitNodeView(
                    exitNodePickerNav = exitNodePickerNav,
                    dataSource = dataSource,
                )
              }
              composable<PeerDetailsRoute> { entry ->
                val route = entry.toRoute<PeerDetailsRoute>()
                val dataSource = remember { PeerDetailsDataSourceImpl() }
                PeerDetailsView(
                    onNavigateBack = { navController.popBackStack() },
                    nodeId = route.nodeId,
                    dataSource = dataSource,
                )
              }
              composable<BugReportRoute> { BugReportView(backTo<SettingsRoute>()) }
              composable<DNSSettingsRoute> {
                val dataSource = remember { DNSSettingsDataSourceImpl() }
                DNSSettingsView(
                    backToSettings = backTo<SettingsRoute>(),
                    dataSource = dataSource,
                )
              }
              composable<SplitTunnelingRoute> { SplitTunnelAppPickerView(backTo<SettingsRoute>()) }
              composable<SubnetRoutingRoute> {
                val dataSource = remember { SubnetRoutingDataSourceImpl() }
                SubnetRoutingView(
                    backToSettings = backTo<SettingsRoute>(),
                    dataSource = dataSource,
                )
              }
              composable<TailnetLockRoute> {
                val dataSource = remember { TailnetLockSetupDataSourceImpl() }
                TailnetLockSetupView(
                    backToSettings = backTo<SettingsRoute>(),
                    dataSource = dataSource,
                )
              }
              composable<AboutRoute> { AboutView(backTo<SettingsRoute>()) }
              composable<MDMSettingsRoute> { MDMSettingsDebugView(backTo<SettingsRoute>()) }
              composable<ManagedByRoute> { ManagedByView(backTo<SettingsRoute>()) }
              composable<UserSwitcherRoute> {
                if (BuildConfig.EXPERIMENTAL_MULTI_PROFILE) {
                  TailnetsView(
                      onNavigateBack = { navController.popBackStack() },
                      onNavigateCustomControl = userSwitcherNav.onNavigateCustomControl,
                      onNavigateToAuthKey = userSwitcherNav.onNavigateToAuthKey,
                  )
                } else {
                  val dataSource = remember { UserSwitcherDataSourceImpl() }
                  val loginActions = remember { LoginActionsDataSourceImpl() }
                  UserSwitcherView(
                      userSwitcherNav = userSwitcherNav,
                      dataSource = dataSource,
                      loginActions = loginActions,
                  )
                }
              }
              composable<PermissionsRoute> {
                PermissionsView(
                    backTo<SettingsRoute>(),
                    { navController.navigate(TaildropDirRoute) },
                    { navController.navigate(NotificationsRoute) },
                )
              }
              composable<TaildropDirRoute> {
                TaildropDirView(
                    backTo<PermissionsRoute>(),
                    directoryPickerLauncher,
                    permissionsViewModel,
                )
              }
              composable<NotificationsRoute> {
                NotificationsView(backTo<PermissionsRoute>(), ::openApplicationSettings)
              }
              composable<IntroRoute>(exitTransition = { fadeOut(animationSpec = tween(150)) }) {
                IntroView(backTo<MainRoute>())
              }
              composable<LoginWithAuthKeyRoute> {
                val dataSource = remember { LoginActionsDataSourceImpl() }
                LoginWithAuthKeyView(
                    customLoginNav = customLoginNav,
                    dataSource = dataSource,
                )
              }
              composable<LoginWithCustomControlRoute> {
                val dataSource = remember { LoginActionsDataSourceImpl() }
                LoginWithCustomControlURLView(
                    customLoginNav = customLoginNav,
                    dataSource = dataSource,
                )
              }
            }
            if (isIntroScreenViewedSet()) {
              navController.navigate(IntroRoute)
              setIntroScreenViewed(true)
            }
          }
        }
        // Login actions are app wide.  If we are told about a browse-to-url, we should render it
        // over whatever screen we happen to be on.
        loginQRCode.collectAsState().value?.let {
          LoginQRView(
              onDismiss = { loginQRCode.set(null) },
              dataSource = loginQRDataSource,
          )
        }
      }
    }
  }

  init {
    // Watch the model's browseToURL and launch the browser when it changes or
    // pop up a QR code to scan
    lifecycleScope.launch {
      Notifier.browseToURL.collect { url ->
        url?.let {
          when (useQRCodeLogin()) {
            false -> Dispatchers.Main.run { login(it) }
            true -> loginQRCode.set(it)
          }
        }
      }
    }
    // Once we see a loginFinished event, clear the QR code which will dismiss the QR dialog.
    lifecycleScope.launch { Notifier.loginFinished.collect { _ -> loginQRCode.set(null) } }
  }

  private fun showOtherVPNConflictDialog() {
    AlertDialog.Builder(this)
        .setTitle(R.string.vpn_permission_denied)
        .setMessage(R.string.multiple_vpn_explainer)
        .setPositiveButton(R.string.go_to_settings) { _, _ ->
          // Intent to open the VPN settings
          val intent = Intent(Settings.ACTION_VPN_SETTINGS)
          startActivity(intent)
        }
        .setNegativeButton(R.string.cancel, null)
        .show()
  }

  fun isAnotherVpnActive(context: Context): Boolean {
    val connectivityManager =
        context.getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
    val activeNetwork = connectivityManager.activeNetwork
    if (activeNetwork != null) {
      val networkCapabilities = connectivityManager.getNetworkCapabilities(activeNetwork)
      if (
          networkCapabilities != null &&
              networkCapabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
      ) {
        return true
      }
    }
    return false
  }

  // Returns true if we should render a QR code instead of launching a browser
  // for login requests
  private fun useQRCodeLogin(): Boolean {
    return AndroidTVUtil.isAndroidTV()
  }

  override fun onNewIntent(intent: Intent) {
    super.onNewIntent(intent)
    if (
        BuildConfig.EXPERIMENTAL_MULTI_PROFILE &&
            intent.getBooleanExtra(AppRestarter.EXTRA_OPEN_TAILNETS, false) &&
            this::navController.isInitialized
    ) {
      navController.navigate(TailnetsRoute) { launchSingleTop = true }
    }
    if (intent.getBooleanExtra(START_AT_ROOT, false)) {
      if (this::navController.isInitialized) {
        val previousEntry = navController.previousBackStackEntry
        TSLog.d("MainActivity", "onNewIntent: previousBackStackEntry = $previousEntry")
        if (previousEntry != null) {
          navController.popBackStack<MainRoute>(inclusive = false)
        } else {
          TSLog.e(
              "MainActivity",
              "onNewIntent: No previous back stack entry, navigating directly to 'main'",
          )
          navController.navigate(MainRoute) { popUpTo<MainRoute> { inclusive = true } }
        }
      }
    }
    deepLinkUri(intent)?.let { uri ->
      val nav = deepLinkNavigator
      if (nav != null) {
        if (!nav.handle(uri)) {
          TSLog.d(TAG, "Deep link handler returned false for $uri")
        }
      } else {
        pendingDeepLink = uri
      }
    }
  }

  private fun deepLinkUri(intent: Intent?): Uri? {
    if (intent?.action != Intent.ACTION_VIEW) return null
    val uri = intent.data ?: return null
    if (uri.scheme != "tailscale" || uri.host != "navigate") return null
    return uri
  }

  private fun login(urlString: String) {
    // Launch coroutine to listen for state changes. When the user completes login, relaunch
    // MainActivity to bring the app back to focus.
    App.get().applicationScope.launch {
      try {
        Notifier.state.collect { state ->
          if (state > Ipn.State.NeedsMachineAuth) {
            // Clear URL because if MainActivity is destroyed while backgrounded, the new instance
            // would hold the old auth URL
            Notifier.browseToURL.set(null)
            val intent =
                Intent(applicationContext, MainActivity::class.java).apply {
                  addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
                  action = Intent.ACTION_MAIN
                  addCategory(Intent.CATEGORY_LAUNCHER)
                  putExtra(START_AT_ROOT, true)
                }
            startActivity(intent)
            // Cancel coroutine once we've logged in
            this@launch.cancel()
          }
        }
      } catch (e: Exception) {
        TSLog.e(TAG, "Login: failed to start MainActivity: $e")
      }
    }
    val url = urlString.toUri()
    try {
      val customTabsIntent = CustomTabsIntent.Builder().build()
      customTabsIntent.launchUrl(this, url)
    } catch (e: Exception) {
      // Fallback to a regular browser if CustomTabsIntent fails
      try {
        val fallbackIntent = Intent(Intent.ACTION_VIEW, url)
        startActivity(fallbackIntent)
      } catch (e: Exception) {
        TSLog.e(TAG, "Login: failed to open browser: $e")
      }
    }
  }

  // Debug-only: keeps the display on while this activity is visible, using the
  // window flag described in the Android "Keep the screen on" guide. The flag is
  // cleared when the setting is turned off or the activity stops, so it never
  // holds a wake lock in the background. Release builds never enable it.
  private fun keepScreenOnWhileVisible() {
    if (!DebugSettings.supported) return
    lifecycleScope.launch {
      repeatOnLifecycle(Lifecycle.State.STARTED) {
        try {
          DebugSettings.keepScreenOn.collect { keep ->
            if (keep) window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
            else window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
          }
        } finally {
          // Runs when the activity stops, as well as on destruction.
          window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        }
      }
    }
  }

  override fun onResume() {
    super.onResume()
    val restrictionsManager =
        this.getSystemService(Context.RESTRICTIONS_SERVICE) as RestrictionsManager
    lifecycleScope.launch(Dispatchers.IO) { MDMSettings.update(App.get(), restrictionsManager) }
  }

  override fun onStop() {
    super.onStop()
    val restrictionsManager =
        this.getSystemService(Context.RESTRICTIONS_SERVICE) as RestrictionsManager
    lifecycleScope.launch(Dispatchers.IO) { MDMSettings.update(App.get(), restrictionsManager) }
  }

  private fun openApplicationSettings() {
    val intent =
        Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).apply {
          putExtra(Settings.EXTRA_APP_PACKAGE, packageName)
        }
    intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
    startActivity(intent)
  }

  private fun isIntroScreenViewedSet(): Boolean {
    return !getSharedPreferences("introScreen", Context.MODE_PRIVATE).getBoolean("seen", false)
  }

  private fun setIntroScreenViewed(seen: Boolean) {
    getSharedPreferences("introScreen", Context.MODE_PRIVATE)
        .edit()
        .putBoolean("seen", seen)
        .apply()
  }
}

class VpnPermissionContract : ActivityResultContract<Intent, Boolean>() {
  override fun createIntent(context: Context, input: Intent): Intent {
    return input
  }

  override fun parseResult(resultCode: Int, intent: Intent?): Boolean {
    return resultCode == Activity.RESULT_OK
  }
}
