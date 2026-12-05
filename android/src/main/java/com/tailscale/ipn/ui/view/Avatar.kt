// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.focusable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.sizeIn
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Person
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ripple
import androidx.compose.runtime.Composable
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import coil3.compose.AsyncImage
import coil3.compose.AsyncImagePainter
import com.tailscale.ipn.R
import com.tailscale.ipn.ui.model.IpnLocal
import com.tailscale.ipn.ui.util.conditional

@Composable
fun Avatar(
    profile: IpnLocal.LoginProfile?,
    size: Int = 50,
    isTv: Boolean,
    action: (() -> Unit)? = null,
    isFocusable: Boolean = false,
    decorative: Boolean = false,
    actionDescription: String? = null,
) {
  val isFocused = remember { mutableStateOf(false) }
  val focusManager = LocalFocusManager.current
  val isIconLoaded = remember { mutableStateOf(false) }

  // Outer Box for the larger focusable and clickable area
  Box(
      contentAlignment = Alignment.Center,
      modifier =
          Modifier.conditional(isTv, { padding(4.dp) })
              .conditional(
                  actionDescription != null && !decorative,
                  {
                    sizeIn(minWidth = 48.dp, minHeight = 48.dp).semantics {
                      contentDescription = actionDescription!!
                      role = Role.Button
                    }
                  },
              )
              .conditional(
                  isTv && isFocusable,
                  {
                    size((size * 1.5f).dp) // Focusable area is larger than the avatar
                  },
              )
              .clip(CircleShape) // Ensure both the focus and click area are circular
              .background(
                  if (isFocused.value) MaterialTheme.colorScheme.surface else Color.Transparent,
              )
              .onFocusChanged { focusState -> isFocused.value = focusState.isFocused }
              .conditional(
                  !decorative,
                  {
                    focusable()
                        .clickable(
                            interactionSource = remember { MutableInteractionSource() },
                            indication =
                                ripple(
                                    bounded = true
                                ), // Apply ripple effect inside circular bounds
                            onClick = {
                              action?.invoke()
                              focusManager.clearFocus() // Clear focus after clicking the avatar
                            },
                        )
                  },
              ),
  ) {
    // Inner Box to hold the avatar content (Icon or AsyncImage)
    Box(
        contentAlignment = Alignment.Center,
        modifier = Modifier.size(size.dp).clip(CircleShape),
    ) {
      // Always display the default icon as a background layer
      if (!isIconLoaded.value) {
        Icon(
            imageVector = Icons.Default.Person,
            contentDescription =
                if (decorative || actionDescription != null) null
                else stringResource(R.string.settings_title),
            modifier =
                Modifier.conditional(
                        isTv,
                        { size((size * 0.8f).dp) },
                    )
                    .clip(CircleShape), // Icon size slightly smaller than the Box
        )
      }

      // Overlay the profile picture if available
      profile?.UserProfile?.ProfilePicURL?.let { url ->
        AsyncImage(
            model = url,
            modifier = Modifier.size(size.dp).clip(CircleShape),
            contentDescription = null,
            onState = { state ->
              if (state is AsyncImagePainter.State.Success) {
                isIconLoaded.value = true
              }
            },
        )
      }
    }
  }
}
