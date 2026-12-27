/**
 * Copyright (c) 2026, Deadline039
 *
 * SPDX-License-Identifier: MIT
 */

#ifndef FIRMWARE_VERSION_H
#define FIRMWARE_VERSION_H

/* Injected by the build system; falls back to dev values when built without CMake. */
#ifndef BUILD_VERSION
#define BUILD_VERSION "dev"
#endif
#ifndef BUILD_HASH
#define BUILD_HASH "unknown"
#endif

#endif
