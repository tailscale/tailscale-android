// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.navigation

import androidx.compose.runtime.remember
import androidx.navigation.NavGraphBuilder
import androidx.navigation.NavHostController
import androidx.navigation.compose.composable
import androidx.navigation.navigation
import androidx.navigation.toRoute
import com.tailscale.ipn.ui.dataSource.ExitNodePickerDataSourceImpl
import com.tailscale.ipn.ui.dataSource.RunExitNodeDataSourceImpl
import com.tailscale.ipn.ui.view.ExitNodePickerView
import com.tailscale.ipn.ui.view.MullvadExitNodePickerListView
import com.tailscale.ipn.ui.view.MullvadExitNodePickerView
import com.tailscale.ipn.ui.view.MullvadInfoView
import com.tailscale.ipn.ui.view.RunExitNodeView
import com.tailscale.ipn.ui.viewModel.ExitNodePickerNav
import kotlinx.serialization.Serializable

@Serializable private data object MullvadRoute

@Serializable private data object MullvadInfoRoute

@Serializable private data class MullvadCountryRoute(val countryCode: String)

@Serializable private data object RunExitNodeRoute

@Serializable private data object ExitNodesGraph

fun NavGraphBuilder.exitNodesGraph(navController: NavHostController) {
  val exitNodePickerNav =
      ExitNodePickerNav(
          onNavigateBackHome = { navController.popBackStack<MainRoute>(inclusive = false) },
          onNavigateBackToExitNodes = navController.backTo<ExitNodesRoute>(),
          onNavigateToMullvad = { navController.navigate(MullvadRoute) },
          onNavigateToMullvadInfo = { navController.navigate(MullvadInfoRoute) },
          onNavigateBackToMullvad = navController.backTo<MullvadRoute>(),
          onNavigateToMullvadCountry = { navController.navigate(MullvadCountryRoute(it)) },
          onNavigateToRunAsExitNode = { navController.navigate(RunExitNodeRoute) },
      )

  navigation<ExitNodesGraph>(startDestination = ExitNodesRoute) {
    composable<ExitNodesRoute> {
      val dataSource = remember { ExitNodePickerDataSourceImpl() }
      ExitNodePickerView(exitNodePickerNav = exitNodePickerNav, dataSource = dataSource)
    }
    composable<MullvadRoute> {
      val dataSource = remember { ExitNodePickerDataSourceImpl() }
      MullvadExitNodePickerListView(exitNodePickerNav = exitNodePickerNav, dataSource = dataSource)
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
      RunExitNodeView(exitNodePickerNav = exitNodePickerNav, dataSource = dataSource)
    }
  }
}
