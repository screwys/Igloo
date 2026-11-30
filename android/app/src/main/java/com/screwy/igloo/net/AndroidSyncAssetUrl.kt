package com.screwy.igloo.net

import io.ktor.http.encodeURLPathPart

fun androidSyncAssetKey(assetId: String, revision: Long): String = "$assetId:$revision"

fun androidSyncAssetPath(assetId: String, revision: Long): String =
    "/api/android/sync/assets/${assetId.encodeURLPathPart()}/file?revision=$revision"

/** Marks background asset downloads so the server caps them apart from on-screen loads. */
const val ANDROID_SYNC_DRAIN_HEADER = "X-Igloo-Sync-Drain"

const val ANDROID_SYNC_ASSET_PACK_PATH = "/api/android/sync/assets/pack"
