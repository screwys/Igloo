package com.screwy.igloo.sync

import com.screwy.igloo.data.dao.AndroidSyncDao
import com.screwy.igloo.data.entity.AndroidSyncAssetEntity
import com.screwy.igloo.log.Logger
import com.screwy.igloo.media.ForegroundPromoter
import com.screwy.igloo.net.Reachability
import com.screwy.igloo.net.ServerBaseUrlProvider
import com.screwy.igloo.net.AndroidSyncHttpException
import com.screwy.igloo.net.ANDROID_SYNC_ASSET_PACK_PATH
import com.screwy.igloo.net.ANDROID_SYNC_DRAIN_HEADER
import com.screwy.igloo.net.androidSyncAssetPath
import com.screwy.igloo.net.iglooJson
import io.ktor.client.HttpClient
import io.ktor.client.plugins.timeout
import io.ktor.client.request.prepareGet
import io.ktor.client.request.preparePost
import io.ktor.client.request.header
import io.ktor.client.request.setBody
import io.ktor.client.statement.bodyAsChannel
import io.ktor.client.statement.bodyAsText
import io.ktor.utils.io.ByteReadChannel
import io.ktor.utils.io.readAvailable
import io.ktor.utils.io.readLine
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.joinAll
import kotlinx.coroutines.launch
import java.util.concurrent.atomic.AtomicBoolean
import kotlinx.serialization.Serializable
import kotlinx.serialization.decodeFromString
import io.ktor.http.ContentType
import io.ktor.http.HttpHeaders
import io.ktor.http.contentType

class AndroidSyncAssetChangedException(
    val nextAttemptAtMs: Long? = null,
) : IllegalStateException("Android asset descriptor changed while downloading")

private const val ASSET_PACK_MAX_ENTRY_BYTES = 1L shl 20
private const val ASSET_PACK_MAX_BYTES = 16L shl 20

internal class AndroidSyncAssetDrainer(
    private val dao: AndroidSyncDao,
    private val client: HttpClient,
    private val baseUrlProvider: ServerBaseUrlProvider,
    private val reachability: Reachability,
    private val foregroundPromoter: ForegroundPromoter,
    mediaRoot: File,
    private val logger: Logger,
    private val nowMsProvider: () -> Long,
) {
    private val syncRoot = File(mediaRoot, "sync").apply { mkdirs() }

    suspend fun drain(youtubeCutoffMs: Long, momentsCutoffMs: Long): AssetSyncResult {
        var downloaded = 0
        var verifiedExisting = 0
        var deferred = 0
        var stale = false
        val serverUnavailable = AtomicBoolean(false)
        var promoted = false
        val claimableBeforeMs = nowMsProvider()
        try {
            while (!stale && !serverUnavailable.get()) {
                val assets =
                    dao.claimableAssets(
                        nowMs = claimableBeforeMs,
                        youtubeCutoffMs = youtubeCutoffMs,
                        momentsCutoffMs = momentsCutoffMs,
                        limit = ASSET_CLAIM_BATCH_SIZE,
                    )
                if (assets.isEmpty()) break
                if (!promoted) {
                    foregroundPromoter.startDownloading(listOf(SYNC_DRAIN_TOKEN))
                    promoted = true
                }
                coroutineScope {
                    val packAssets = assets.filter(AndroidSyncAssetEntity::isPackEligible)
                    val directAssets = assets.filterNot(AndroidSyncAssetEntity::isPackEligible)
                    val work = Channel<AndroidSyncAssetEntity>(ASSET_WORKER_COUNT * 2)
                    val results = Channel<DrainResult>(ASSET_WORKER_COUNT * 2)
                    val producer =
                        launch(Dispatchers.IO) {
                            directAssets.forEach { work.send(it) }
                            work.close()
                        }
                    val packWorker =
                        launch(Dispatchers.IO) {
                            for (batch in packAssets.boundedPackBatches()) {
                                if (serverUnavailable.get()) break
                                downloadPack(batch).forEach {
                                    if (it == DrainResult.ServerUnavailable) serverUnavailable.set(true)
                                    results.send(it)
                                }
                            }
                        }
                    val workers =
                        List(ASSET_WORKER_COUNT) {
                            launch(Dispatchers.IO) {
                                for (asset in work) {
                                    // The rest would fail the same way; they stay claimable.
                                    if (serverUnavailable.get()) continue
                                    val result = downloadOrVerify(asset)
                                    if (result == DrainResult.ServerUnavailable) serverUnavailable.set(true)
                                    results.send(result)
                                }
                            }
                        }
                    val closer = launch {
                        producer.join()
                        workers.joinAll()
                        packWorker.join()
                        results.close()
                    }
                    for (result in results) {
                        when (result) {
                            DrainResult.Downloaded -> downloaded++
                            DrainResult.VerifiedExisting -> verifiedExisting++
                            DrainResult.Deferred, DrainResult.ServerUnavailable -> deferred++
                            DrainResult.AssetChanged -> stale = true
                        }
                    }
                    closer.join()
                }
            }
        } finally {
            if (promoted) foregroundPromoter.finishedBatch(listOf(SYNC_DRAIN_TOKEN))
        }
        val nextAttemptAtMs =
            dao.earliestAssetAttemptAfter(claimableBeforeMs, youtubeCutoffMs, momentsCutoffMs)
        if (promoted) {
            logger.info(
                event = "android_sync_asset_drain_done",
                fields =
                    mapOf(
                        "downloaded" to downloaded,
                        "verified_existing" to verifiedExisting,
                        "deferred" to deferred,
                    ),
            )
        }
        if (stale) throw AndroidSyncAssetChangedException(nextAttemptAtMs)
        return AssetSyncResult(nextAttemptAtMs)
    }

    suspend fun deleteFilesForAssets(
        assets: List<AndroidSyncAssetEntity>,
    ): AssetFileDeleteStats {
        if (assets.isEmpty()) return AssetFileDeleteStats()
        val root = syncRoot.absoluteFile
        if (!root.exists()) return AssetFileDeleteStats()
        val rootPath = normalizedAbsolutePath(root)
        val rootPrefix = rootPath + File.separator
        val candidates = linkedSetOf<File>()
        assets.forEach { asset ->
            asset.localPath?.takeIf(String::isNotBlank)?.let { candidates += File(it) }
            val finalFile = finalFileFor(asset)
            candidates += finalFile
            candidates += File(finalFile.parentFile, finalFile.name + ".part")
        }
        val existing = candidates.mapNotNull { file ->
            val path = runCatching { normalizedAbsolutePath(file) }.getOrNull()
                ?: return@mapNotNull null
            if (!(path == rootPath || path.startsWith(rootPrefix)) || !file.isFile) null
            else file to path
        }
        if (existing.isEmpty()) return AssetFileDeleteStats()
        val retained =
            dao.verifiedLocalPaths().mapNotNullTo(hashSetOf()) { path ->
                runCatching { normalizedAbsolutePath(File(path)) }.getOrNull()
            }

        var files = 0
        var bytes = 0L
        existing.forEach { (file, path) ->
            if (path in retained) return@forEach
            val size = file.length()
            if (file.delete()) {
                files++
                bytes += size
            }
        }
        return AssetFileDeleteStats(files, bytes)
    }

    private fun normalizedAbsolutePath(file: File): String =
        file.absoluteFile.toPath().normalize().toString()

    private suspend fun downloadOrVerify(asset: AndroidSyncAssetEntity): DrainResult {
        val finalFile = finalFileFor(asset)
        if (finalFile.exists() && verifyFile(finalFile, asset)) {
            markVerified(asset, finalFile)
            return DrainResult.VerifiedExisting
        }
        if (finalFile.isFile) finalFile.delete()

        finalFile.parentFile?.mkdirs()
        val partFile = File(finalFile.parentFile, finalFile.name + ".part")
        if (partFile.length() > asset.sizeBytes) partFile.delete()
        var resumeAt = partFile.takeIf(File::isFile)?.length() ?: 0L
        try {
            val url =
                baseUrlProvider.baseUrl().trimEnd('/') +
                    androidSyncAssetPath(asset.assetId, asset.revision)
            return client
                .prepareGet(url) {
                    timeout {
                        requestTimeoutMillis = ASSET_REQUEST_TIMEOUT_MS
                        connectTimeoutMillis = ASSET_CONNECT_TIMEOUT_MS
                        socketTimeoutMillis = ASSET_SOCKET_TIMEOUT_MS
                    }
                    header(ANDROID_SYNC_DRAIN_HEADER, "1")
                    if (resumeAt > 0) header(HttpHeaders.Range, "bytes=$resumeAt-")
                }
                .execute { response ->
                    when (val status = response.status.value) {
                        404 -> {
                            partFile.delete()
                            defer(asset, changed = true)
                        }
                        409 -> {
                            partFile.delete()
                            val error = AndroidSyncHttpException(
                                label = "asset:${asset.assetId}",
                                statusCode = status,
                                body = response.bodyAsText(),
                            )
                            defer(asset, changed = error.isAssetChanged)
                        }
                        416 -> {
                            partFile.delete()
                            defer(asset)
                        }
                        500 -> defer(asset)
                        !in 200..299 -> defer(asset, serverUnavailable = true)
                        else -> {
                            if (status == 206) {
                                val contentRange = response.headers[HttpHeaders.ContentRange].orEmpty()
                                if (!contentRange.startsWith("bytes $resumeAt-") ||
                                    !contentRange.endsWith("/${asset.sizeBytes}")
                                ) {
                                    partFile.delete()
                                    return@execute defer(asset, changed = true)
                                }
                            } else if (resumeAt > 0) {
                                partFile.delete()
                                resumeAt = 0
                            }
                            copyAssetBodyToFile(
                                response.bodyAsChannel(),
                                partFile,
                                asset.sizeBytes,
                                resumeAt,
                            )
                            if (!verifyFile(partFile, asset)) {
                                partFile.delete()
                                defer(asset, changed = true)
                            } else {
                                Files.move(
                                    partFile.toPath(),
                                    finalFile.toPath(),
                                    StandardCopyOption.ATOMIC_MOVE,
                                    StandardCopyOption.REPLACE_EXISTING,
                                )
                                markVerified(asset, finalFile)
                                DrainResult.Downloaded
                            }
                        }
                    }
                }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            val transport = e is IOException || e.isLikelyTransportFailure()
            if (transport) reachability.downgrade()
            return defer(asset, serverUnavailable = transport)
        }
    }

    private suspend fun downloadPack(assets: List<AndroidSyncAssetEntity>): List<DrainResult> {
        if (assets.isEmpty()) return emptyList()
        val results = mutableListOf<DrainResult>()
        val pending = mutableListOf<AndroidSyncAssetEntity>()
        for (asset in assets) {
            val finalFile = finalFileFor(asset)
            if (finalFile.exists() && verifyFile(finalFile, asset)) {
                markVerified(asset, finalFile)
                results += DrainResult.VerifiedExisting
            } else {
                if (finalFile.isFile) finalFile.delete()
                pending += asset
            }
        }
        if (pending.isEmpty()) return results

        val incomplete = pending.toMutableSet()
        try {
            val url = baseUrlProvider.baseUrl().trimEnd('/') + ANDROID_SYNC_ASSET_PACK_PATH
            client.preparePost(url) {
                timeout {
                    requestTimeoutMillis = ASSET_REQUEST_TIMEOUT_MS
                    connectTimeoutMillis = ASSET_CONNECT_TIMEOUT_MS
                    socketTimeoutMillis = ASSET_SOCKET_TIMEOUT_MS
                }
                contentType(ContentType.Application.Json)
                setBody(
                    AssetPackRequest(
                        pending.map { AssetPackRef(asset_id = it.assetId, revision = it.revision) }
                    )
                )
            }.execute { response ->
                val status = response.status.value
                if (status !in 200..299) {
                    val changed =
                        status == 409 &&
                            AndroidSyncHttpException(
                                label = "asset-pack",
                                statusCode = status,
                                body = response.bodyAsText(),
                            ).isAssetChanged
                    for (asset in incomplete) {
                        results += defer(asset, changed, serverUnavailable = status != 409 && status != 500)
                    }
                    return@execute
                }
                val channel = response.bodyAsChannel()
                require(channel.readLine() == ASSET_PACK_MAGIC) { "invalid asset pack" }
                for (asset in pending) {
                    val header =
                        iglooJson.decodeFromString<AssetPackHeader>(
                            requireNotNull(channel.readLine()) { "truncated asset pack header" }
                        )
                    require(
                        header.asset_id == asset.assetId && header.revision == asset.revision &&
                            header.size_bytes == asset.sizeBytes && header.content_type == asset.contentType
                    ) { "asset pack descriptor changed" }
                    val finalFile = finalFileFor(asset)
                    finalFile.parentFile?.mkdirs()
                    val partFile = File(finalFile.parentFile, finalFile.name + ".part")
                    partFile.delete()
                    copyExactAssetBodyToFile(channel, partFile, asset.sizeBytes)
                    Files.move(
                        partFile.toPath(),
                        finalFile.toPath(),
                        StandardCopyOption.ATOMIC_MOVE,
                        StandardCopyOption.REPLACE_EXISTING,
                    )
                    markVerified(asset, finalFile)
                    incomplete.remove(asset)
                    results += DrainResult.Downloaded
                }
                logger.info(
                    event = "android_sync_asset_pack_done",
                    fields =
                        mapOf(
                            "assets" to pending.size,
                            "bytes" to pending.sumOf(AndroidSyncAssetEntity::sizeBytes),
                        ),
                )
            }
        } catch (e: CancellationException) {
            incomplete.forEach { partFileFor(it).delete() }
            throw e
        } catch (e: Exception) {
            incomplete.forEach { partFileFor(it).delete() }
            val transport = e is IOException || e.isLikelyTransportFailure()
            if (transport) reachability.downgrade()
            for (asset in incomplete) {
                results += defer(asset, changed = e is IllegalArgumentException, serverUnavailable = transport)
            }
        }
        return results
    }

    private suspend fun copyExactAssetBodyToFile(
        channel: ByteReadChannel,
        file: File,
        expectedBytes: Long,
    ) {
        var remaining = expectedBytes
        val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
        file.outputStream().use { output ->
            while (remaining > 0) {
                val read = channel.readAvailable(buffer, 0, minOf(buffer.size.toLong(), remaining).toInt())
                if (read == -1) throw IOException("asset pack entry is truncated")
                if (read == 0) continue
                output.write(buffer, 0, read)
                remaining -= read
            }
        }
    }

    private fun partFileFor(asset: AndroidSyncAssetEntity): File {
        val finalFile = finalFileFor(asset)
        return File(finalFile.parentFile, finalFile.name + ".part")
    }

    private suspend fun markVerified(asset: AndroidSyncAssetEntity, file: File) {
        val nowMs = nowMsProvider()
        if (dao.markVerified(asset.assetId, asset.revision, file.absolutePath, nowMs) == 0) {
            file.delete()
            return
        }
        if (asset.ownerKind == "youtube_video" && asset.isYoutubeVideoPrimaryBinary()) {
            dao.markOfflineYoutubeVideoDownloaded(asset.ownerId, nowMs)
        }
    }

    private suspend fun defer(
        asset: AndroidSyncAssetEntity,
        changed: Boolean = false,
        serverUnavailable: Boolean = false,
    ): DrainResult {
        dao.deferAsset(asset.assetId, asset.revision, nowMsProvider() + ASSET_RETRY_MS)
        return when {
            changed -> DrainResult.AssetChanged
            serverUnavailable -> DrainResult.ServerUnavailable
            else -> DrainResult.Deferred
        }
    }

    private suspend fun copyAssetBodyToFile(
        channel: ByteReadChannel,
        file: File,
        expectedBytes: Long,
        initialBytes: Long = 0,
    ) {
        var total = initialBytes
        val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
        FileOutputStream(file, initialBytes > 0).use { output ->
            while (true) {
                val read = channel.readAvailable(buffer, 0, buffer.size)
                if (read == -1) break
                if (read == 0) continue
                total += read
                if (total > expectedBytes) throw IOException("asset response exceeds manifest size")
                output.write(buffer, 0, read)
            }
        }
        if (total != expectedBytes) throw IOException("asset response does not match manifest size")
    }

    private fun finalFileFor(asset: AndroidSyncAssetEntity): File =
        File(
            File(syncRoot, safePathSegment(asset.bucket)),
            buildString {
                append(safePathSegment(asset.assetId))
                append("-r")
                append(asset.revision)
                append("-s")
                append(asset.sizeBytes)
                append('-')
                append(safePathSegment(asset.contentType.orEmpty()))
                append('.')
                append(extFor(asset.contentType))
            },
        )

    private fun verifyFile(file: File, asset: AndroidSyncAssetEntity): Boolean =
        file.isFile && file.length() == asset.sizeBytes

    private sealed interface DrainResult {
        data object VerifiedExisting : DrainResult

        data object Downloaded : DrainResult

        data object Deferred : DrainResult

        /** The failure is not about this asset, so the pass stops instead of trying the rest. */
        data object ServerUnavailable : DrainResult

        data object AssetChanged : DrainResult
    }

    private companion object {
        const val ASSET_WORKER_COUNT = 4
        const val ASSET_CLAIM_BATCH_SIZE = 64
        const val ASSET_REQUEST_TIMEOUT_MS = 15 * 60 * 1000L
        const val ASSET_CONNECT_TIMEOUT_MS = 30 * 1000L
        const val ASSET_SOCKET_TIMEOUT_MS = 2 * 60 * 1000L
        const val ASSET_RETRY_MS = 30_000L
        const val SYNC_DRAIN_TOKEN = "__android_sync_drain__"
        const val ASSET_PACK_MAGIC = "IGLOO-ASSET-PACK-1"

        fun extFor(contentType: String?): String =
            when (contentType?.substringBefore(";")?.trim()?.lowercase()) {
                "image/jpeg" -> "jpg"
                "image/png" -> "png"
                "image/webp" -> "webp"
                "image/gif" -> "gif"
                "video/mp4" -> "mp4"
                "video/webm" -> "webm"
                "video/x-matroska" -> "mkv"
                "video/quicktime" -> "mov"
                "audio/mpeg" -> "mp3"
                "audio/mp4" -> "m4a"
                "audio/aac" -> "aac"
                "audio/ogg" -> "ogg"
                "text/vtt" -> "vtt"
                else -> "bin"
            }

        fun safePathSegment(raw: String): String =
            raw.map { c -> if (c.isLetterOrDigit() || c == '.' || c == '_' || c == '-') c else '_' }
                .joinToString("")
    }
}

private fun AndroidSyncAssetEntity.isPackEligible(): Boolean =
    sizeBytes in 1..ASSET_PACK_MAX_ENTRY_BYTES &&
        when (assetKind) {
            "avatar",
            "banner",
            "post_thumbnail",
            "dearrow_thumbnail",
            "subtitle",
            "preview_track_json",
            "preview_sprite" -> true
            else -> false
        }

private fun List<AndroidSyncAssetEntity>.boundedPackBatches(): List<List<AndroidSyncAssetEntity>> {
    if (isEmpty()) return emptyList()
    val batches = mutableListOf<List<AndroidSyncAssetEntity>>()
    var batch = mutableListOf<AndroidSyncAssetEntity>()
    var bytes = 0L
    for (asset in this) {
        if (batch.isNotEmpty() && bytes + asset.sizeBytes > ASSET_PACK_MAX_BYTES) {
            batches += batch
            batch = mutableListOf()
            bytes = 0
        }
        batch += asset
        bytes += asset.sizeBytes
    }
    if (batch.isNotEmpty()) batches += batch
    return batches
}

@Serializable
private data class AssetPackRequest(val assets: List<AssetPackRef>)

@Serializable
private data class AssetPackRef(val asset_id: String, val revision: Long)

@Serializable
private data class AssetPackHeader(
    val asset_id: String,
    val revision: Long,
    val size_bytes: Long,
    val content_type: String,
)

internal data class AssetFileDeleteStats(val files: Int = 0, val bytes: Long = 0)
