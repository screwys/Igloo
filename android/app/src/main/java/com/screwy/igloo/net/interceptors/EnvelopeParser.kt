package com.screwy.igloo.net.interceptors

import android.util.Log
import com.screwy.igloo.data.PreferencesRepo
import io.ktor.client.HttpClientConfig
import io.ktor.client.plugins.api.createClientPlugin
import io.ktor.http.isSuccess

/**
 * Reads envelope headers from every response without touching its body:
 *
 *  - any response from the Igloo host marks it reachable;
 *  - `X-Igloo-Server-Time-Ms` on a 2xx response
 *    → `PreferencesRepo.setServerTimeOffsetMs(server_time_ms - deviceNow)`.
 *
 * Bodies are never duplicated, so image and asset downloads stream once. Error paths
 * (4xx/5xx) own their own envelope parsing in `IglooError.classify`.
 *
 * PreferencesRepo is passed as a lambda so pre-login HTTP calls (`/api/auth/login`,
 * `/api/health/live`) do not depend on the authenticated Room graph.
 */
object EnvelopeParser {

    private const val TAG = "EnvelopeParser"
    private const val SERVER_TIME_HEADER = "X-Igloo-Server-Time-Ms"

    fun install(
        config: HttpClientConfig<*>,
        prefsProvider: () -> PreferencesRepo?,
        nowMsProvider: () -> Long = { System.currentTimeMillis() },
        hostResolver: (() -> String)? = null,
        onReachable: () -> Unit = {},
        urlMatcher: ((String) -> Boolean)? = null,
    ) {
        config.install(
            createClientPlugin("IglooEnvelopeHeaders") {
                onResponse { response ->
                    val iglooHost = hostResolver?.invoke().orEmpty()
                    val matches = urlMatcher?.invoke(response.call.request.url.toString())
                        ?: (iglooHost.isNotEmpty() && response.call.request.url.host.lowercase() == iglooHost)
                    if (matches) onReachable()
                    if (!response.status.isSuccess()) return@onResponse
                    val serverTimeMs = response.headers[SERVER_TIME_HEADER]?.trim()?.toLongOrNull()
                        ?: return@onResponse
                    updateServerTime(prefsProvider(), serverTimeMs, nowMsProvider)
                }
            },
        )
    }

    private suspend fun updateServerTime(
        prefs: PreferencesRepo?,
        serverTimeMs: Long,
        nowMsProvider: () -> Long,
    ) {
        if (prefs == null) return
        runCatching { prefs.setServerTimeOffsetMs(serverTimeMs - nowMsProvider()) }
            .onFailure { Log.w(TAG, "setServerTimeOffsetMs failed", it) }
    }
}
