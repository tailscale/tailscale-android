// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.dataSource

import android.net.Uri
import com.tailscale.ipn.App
import kotlinx.coroutines.flow.StateFlow

interface TaildropDirectoryDataSource {
  val currentDir: StateFlow<String?>

  fun save(uri: Uri)
}

class TaildropDirectoryDataSourceImpl : TaildropDirectoryDataSource {
  private val store = App.get().taildropDirectoryStore

  override val currentDir: StateFlow<String?> = store.currentDir

  override fun save(uri: Uri) = store.save(uri)
}
