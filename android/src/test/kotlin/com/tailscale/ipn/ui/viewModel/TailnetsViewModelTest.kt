// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.viewModel

import androidx.lifecycle.ViewModelStore
import com.tailscale.ipn.ui.model.Tailnets
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.*
import org.junit.Assert.*
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class TailnetsViewModelTest {
  @Test
  fun singleFlightFailureAndRetry() = runTest {
    Dispatchers.setMain(StandardTestDispatcher(testScheduler))
    val responses = mutableListOf<(Result<Tailnets.Status>) -> Unit>()
    val vm = TailnetsViewModel { responses.add(it) }
    val store = ViewModelStore().apply { put("tailnets", vm) }
    try {
      vm.startPolling()
      runCurrent()
      assertEquals(1, responses.size)
      vm.refresh()
      advanceTimeBy(10_000)
      runCurrent()
      assertEquals("slow fetch must not accumulate requests", 1, responses.size)
      responses[0](Result.failure(IllegalStateException("Offline")))
      runCurrent()
      assertEquals("Offline", vm.loadError.value)
      assertNull(vm.status.value)
      vm.refresh()
      runCurrent()
      assertEquals(2, responses.size)
      val connected = Tailnets.Status(active = true, primary = "home")
      responses[1](Result.success(connected))
      runCurrent()
      assertEquals(connected, vm.status.value)
      assertNull(vm.loadError.value)
      vm.refresh()
      runCurrent()
      responses[2](Result.failure(IllegalStateException("No response")))
      runCurrent()
      assertEquals("keep useful content while warning of stale status", connected, vm.status.value)
      assertEquals("No response", vm.loadError.value)
    } finally {
      vm.stopPolling()
      store.clear()
      Dispatchers.resetMain()
    }
  }
}
