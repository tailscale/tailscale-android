// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.viewModel

import androidx.lifecycle.ViewModel
import androidx.lifecycle.ViewModelProvider
import com.tailscale.ipn.ui.dataSource.TaildropDirectoryDataSource
import kotlinx.coroutines.flow.StateFlow

class PermissionsViewModelFactory(private val dataSource: TaildropDirectoryDataSource) :
    ViewModelProvider.Factory {
  @Suppress("UNCHECKED_CAST")
  override fun <T : ViewModel> create(modelClass: Class<T>): T {
    if (modelClass.isAssignableFrom(PermissionsViewModel::class.java)) {
      return PermissionsViewModel(dataSource) as T
    }
    throw IllegalArgumentException("Unknown ViewModel class: ${modelClass.name}")
  }
}

class PermissionsViewModel(dataSource: TaildropDirectoryDataSource) : ViewModel() {
  val currentDir: StateFlow<String?> = dataSource.currentDir
}
