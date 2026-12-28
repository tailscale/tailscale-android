// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.navigation

import android.net.Uri
import androidx.activity.result.ActivityResultLauncher
import androidx.compose.runtime.remember
import androidx.navigation.NavGraphBuilder
import androidx.navigation.NavHostController
import androidx.navigation.compose.composable
import androidx.navigation.navigation
import com.tailscale.ipn.BuildConfig
import com.tailscale.ipn.ui.dataSource.DNSSettingsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.LoginActionsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.SettingsDataSourceImpl
import com.tailscale.ipn.ui.dataSource.SubnetRoutingDataSourceImpl
import com.tailscale.ipn.ui.dataSource.TailnetLockSetupDataSourceImpl
import com.tailscale.ipn.ui.dataSource.UserSwitcherDataSourceImpl
import com.tailscale.ipn.ui.view.AboutView
import com.tailscale.ipn.ui.view.BugReportView
import com.tailscale.ipn.ui.view.DNSSettingsView
import com.tailscale.ipn.ui.view.LoginWithAuthKeyView
import com.tailscale.ipn.ui.view.LoginWithCustomControlURLView
import com.tailscale.ipn.ui.view.MDMSettingsDebugView
import com.tailscale.ipn.ui.view.ManagedByView
import com.tailscale.ipn.ui.view.NotificationsView
import com.tailscale.ipn.ui.view.PermissionsView
import com.tailscale.ipn.ui.view.SettingsView
import com.tailscale.ipn.ui.view.SplitTunnelAppPickerView
import com.tailscale.ipn.ui.view.SubnetRoutingView
import com.tailscale.ipn.ui.view.TaildropDirView
import com.tailscale.ipn.ui.view.TailnetLockSetupView
import com.tailscale.ipn.ui.view.TailnetsView
import com.tailscale.ipn.ui.view.UserSwitcherView
import com.tailscale.ipn.ui.viewModel.AppViewModel
import com.tailscale.ipn.ui.viewModel.CustomLoginNav
import com.tailscale.ipn.ui.viewModel.MainViewModel
import com.tailscale.ipn.ui.viewModel.PermissionsViewModel
import com.tailscale.ipn.ui.viewModel.SettingsNav
import com.tailscale.ipn.ui.viewModel.UserSwitcherNav
import kotlinx.serialization.Serializable

@Serializable private data object BugReportRoute

@Serializable private data object DNSSettingsRoute

@Serializable private data object SplitTunnelingRoute

@Serializable private data object TailnetLockRoute

@Serializable private data object SubnetRoutingRoute

@Serializable private data object AboutRoute

@Serializable private data object MDMSettingsRoute

@Serializable private data object ManagedByRoute

@Serializable private data object UserSwitcherRoute

@Serializable private data object PermissionsRoute

@Serializable private data object TaildropDirRoute

@Serializable private data object NotificationsRoute

@Serializable private data object LoginWithAuthKeyRoute

@Serializable private data object LoginWithCustomControlRoute

@Serializable private data object SettingsGraph

fun NavGraphBuilder.settingsGraph(
    navController: NavHostController,
    mainViewModel: MainViewModel,
    appViewModel: AppViewModel,
    permissionsViewModel: PermissionsViewModel,
    directoryPickerLauncher: ActivityResultLauncher<Uri?>,
    onOpenAppSettings: () -> Unit,
) {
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
          onNavigateToTailnets = { navController.navigate(TailnetsRoute) },
          onNavigateToPermissions = { navController.navigate(PermissionsRoute) },
          onBackToSettings = navController.backTo<SettingsRoute>(),
          onNavigateBackHome = navController.backTo<MainRoute>(),
      )
  val userSwitcherNav =
      UserSwitcherNav(
          backToSettings = navController.backTo<SettingsRoute>(),
          onNavigateHome = navController.backTo<MainRoute>(),
          onNavigateCustomControl = { navController.navigate(LoginWithCustomControlRoute) },
          onNavigateToAuthKey = { navController.navigate(LoginWithAuthKeyRoute) },
      )
  val customLoginNav =
      CustomLoginNav(
          onNavigateHome = navController.backTo<MainRoute>(),
          backToSettings = navController.backTo<UserSwitcherRoute>(),
      )

  navigation<SettingsGraph>(startDestination = SettingsRoute) {
    composable<SettingsRoute> {
      val dataSource = remember { SettingsDataSourceImpl() }
      SettingsView(
          settingsNav = settingsNav,
          dataSource = dataSource,
          mainViewModel = mainViewModel,
          appViewModel = appViewModel,
      )
    }
    composable<BugReportRoute> { BugReportView(navController.backTo<SettingsRoute>()) }
    composable<DNSSettingsRoute> {
      val dataSource = remember { DNSSettingsDataSourceImpl() }
      DNSSettingsView(
          backToSettings = navController.backTo<SettingsRoute>(),
          dataSource = dataSource,
      )
    }
    composable<SplitTunnelingRoute> {
      SplitTunnelAppPickerView(navController.backTo<SettingsRoute>())
    }
    composable<SubnetRoutingRoute> {
      val dataSource = remember { SubnetRoutingDataSourceImpl() }
      SubnetRoutingView(
          backToSettings = navController.backTo<SettingsRoute>(),
          dataSource = dataSource,
      )
    }
    composable<TailnetLockRoute> {
      val dataSource = remember { TailnetLockSetupDataSourceImpl() }
      TailnetLockSetupView(
          backToSettings = navController.backTo<SettingsRoute>(),
          dataSource = dataSource,
      )
    }
    composable<AboutRoute> { AboutView(navController.backTo<SettingsRoute>()) }
    composable<MDMSettingsRoute> { MDMSettingsDebugView(navController.backTo<SettingsRoute>()) }
    composable<ManagedByRoute> { ManagedByView(navController.backTo<SettingsRoute>()) }
    composable<TailnetsRoute> {
      TailnetsView(
          onNavigateBack = { navController.popBackStack() },
          onNavigateCustomControl = userSwitcherNav.onNavigateCustomControl,
          onNavigateToAuthKey = userSwitcherNav.onNavigateToAuthKey,
      )
    }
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
          navController.backTo<SettingsRoute>(),
          { navController.navigate(TaildropDirRoute) },
          { navController.navigate(NotificationsRoute) },
      )
    }
    composable<TaildropDirRoute> {
      TaildropDirView(
          navController.backTo<PermissionsRoute>(),
          directoryPickerLauncher,
          permissionsViewModel,
      )
    }
    composable<NotificationsRoute> {
      NotificationsView(navController.backTo<PermissionsRoute>(), onOpenAppSettings)
    }
    composable<LoginWithAuthKeyRoute> {
      val dataSource = remember { LoginActionsDataSourceImpl() }
      LoginWithAuthKeyView(customLoginNav = customLoginNav, dataSource = dataSource)
    }
    composable<LoginWithCustomControlRoute> {
      val dataSource = remember { LoginActionsDataSourceImpl() }
      LoginWithCustomControlURLView(customLoginNav = customLoginNav, dataSource = dataSource)
    }
  }
}
