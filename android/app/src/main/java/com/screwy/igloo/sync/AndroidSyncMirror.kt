package com.screwy.igloo.sync

import androidx.room.immediateTransaction
import androidx.room.useWriterConnection
import com.screwy.igloo.data.IglooDatabase
import com.screwy.igloo.data.PreferencesRepo
import com.screwy.igloo.data.dao.AndroidSyncDao
import com.screwy.igloo.data.entity.AndroidSyncAssetEntity
import com.screwy.igloo.data.entity.AndroidSyncHeadEntity
import com.screwy.igloo.data.entity.AndroidSyncStateEntity
import com.screwy.igloo.data.entity.VideoEntity
import com.screwy.igloo.data.entity.StoredVideo
import com.screwy.igloo.data.entity.StoredChannel
import com.screwy.igloo.data.entity.StoredChannelProfile
import com.screwy.igloo.log.Logger
import com.screwy.igloo.media.ForegroundPromoter
import com.screwy.igloo.net.AndroidSyncApi
import com.screwy.igloo.net.AndroidSyncAssetDto
import com.screwy.igloo.net.AndroidSyncChangeDto
import com.screwy.igloo.net.AndroidSyncDecodeException
import com.screwy.igloo.net.AndroidSyncHttpException
import com.screwy.igloo.net.AndroidSyncOwnerRequest
import com.screwy.igloo.net.AndroidSyncPageResponse
import com.screwy.igloo.net.AndroidSyncReconcileResponse
import com.screwy.igloo.net.AndroidSyncRetentionRequest
import com.screwy.igloo.net.Reachability
import com.screwy.igloo.net.ServerBaseUrlProvider
import com.screwy.igloo.outbox.OutboxRejectedMutation
import io.ktor.client.HttpClient
import java.io.File
import java.io.IOException
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.delay
import kotlinx.coroutines.yield
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

class AndroidSyncMirror(
    private val db: IglooDatabase,
    private val dao: AndroidSyncDao,
    private val api: AndroidSyncApi,
    client: HttpClient,
    baseUrlProvider: ServerBaseUrlProvider,
    private val reachability: Reachability,
    foregroundPromoter: ForegroundPromoter,
    mediaRoot: File,
    private val logger: Logger,
    private val retentionProvider: suspend () -> AndroidSyncRetentionRequest = {
        AndroidSyncRetentionRequest(
            feedDays = PreferencesRepo.Defaults.RETENTION_DAYS_FEED,
            youtubeDays = PreferencesRepo.Defaults.RETENTION_DAYS_YOUTUBE,
            momentsDays = PreferencesRepo.Defaults.RETENTION_DAYS_MOMENTS,
            storyHours = PreferencesRepo.Defaults.STORIES_WINDOW_HOURS,
        )
    },
    private val serverNowMsProvider: () -> Long = { System.currentTimeMillis() },
    private val metadataRetryDelaysMs: List<Long> = METADATA_RETRY_DELAYS_MS,
) {
    private val metadataPageMutex = Mutex()
    private val healthReporter =
        AndroidSyncHealthReporter(
            dao = dao,
            api = api,
            reachability = reachability,
            logger = logger,
            nowMsProvider = serverNowMsProvider,
        )
    private val assetDrainer =
        AndroidSyncAssetDrainer(
            dao = dao,
            client = client,
            baseUrlProvider = baseUrlProvider,
            reachability = reachability,
            foregroundPromoter = foregroundPromoter,
            mediaRoot = mediaRoot,
            logger = logger,
            nowMsProvider = serverNowMsProvider,
        )

    suspend fun syncOnce(protectionChanged: Boolean = false) {
        syncMetadataOnce(protectionChanged)
        syncAssetsOnce()
    }

    suspend fun syncMetadataOnce(protectionChanged: Boolean = false) {
        syncMetadataAndPrune(protectionChanged)
    }

    private suspend fun syncMetadataAndPrune(protectionChanged: Boolean) {
        val retention = retentionProvider().validated()
        syncMetadata(retention)
        prune(retention, protectionChanged)

        val state = requireChangesState()
        healthReporter.report(state.cursor, retention)
    }

    suspend fun syncAssetsOnce(): AssetSyncResult {
        val retention = retentionProvider().validated()
        val state = requireChangesState()
        val result = try {
            assetDrainer.drain(youtubeCutoffMs(retention), momentsCutoffMs(retention))
        } catch (e: Exception) {
            if (e is CancellationException) throw e
            if (e is AndroidSyncAssetChangedException) throw e
            healthReporter.report(state.cursor, retention)
            throw e
        }
        healthReporter.report(requireChangesState().cursor, retention)
        return result
    }

    suspend fun syncPriorityStateOnce(): PriorityStateSyncResult = syncPriorityState()

    private suspend fun syncPriorityState(): PriorityStateSyncResult {
        if (reachability.state.value is Reachability.State.Offline) {
            return PriorityStateSyncResult()
        }
        val mainState =
            dao.syncState()?.takeIf { it.mode == MODE_CHANGES }
                ?: return PriorityStateSyncResult()
        val retention = retentionProvider().validated()
        var cursor =
            db.preferenceDao().getValue(PRIORITY_STATE_CURSOR_KEY)
                ?.takeIf(String::isNotBlank)
                ?: mainState.cursor
        var resetAttempted = false
        var metadataRequired = false
        while (true) {
            val applied =
                try {
                    metadataPageMutex.withLock {
                        if (dao.syncState()?.mode != MODE_CHANGES) return@withLock null
                        val fetched = api.priorityState(retention, cursor)
                        fetched.validate(cursor)
                        require(
                            fetched.changes.all { it.owner_kind in PRIORITY_STATE_OWNER_KINDS }
                        ) {
                            "priority state response contained a non-state owner"
                        }
                        val pageNeedsMetadata = db.useWriterConnection { connection ->
                            connection.immediateTransaction {
                                val pendingRows = db.outboxDao().pendingRows()
                                val overlay = PendingMutationOverlay.capture(pendingRows)
                                val deletedAssets = mutableListOf<AndroidSyncAssetEntity>()
                                val selectionExpanded = expandsSelection(fetched.changes)
                                fetched.changes.forEach { applyThinState(it, deletedAssets) }
                                overlay.restore(db)
                                if (selectionExpanded) markBootstrapRequired()
                                db.preferenceDao().put(
                                    PRIORITY_STATE_CURSOR_KEY,
                                    fetched.next_cursor,
                                    serverNowMsProvider(),
                                )
                                selectionExpanded ||
                                    fetched.changes.any(AndroidSyncChangeDto::protectsContent) ||
                                    dao.syncState()?.bootstrapRequired == true
                            }
                        }
                        PriorityPageResult(fetched, pageNeedsMetadata)
                    }
                } catch (e: AndroidSyncHttpException) {
                    if (!e.isSyncResetRequired || resetAttempted) throw e
                    cursor =
                        metadataPageMutex.withLock {
                            db.preferenceDao().delete(PRIORITY_STATE_CURSOR_KEY)
                            dao.syncState()?.takeIf { it.mode == MODE_CHANGES }?.cursor
                        } ?: return PriorityStateSyncResult(metadataRequired)
                    resetAttempted = true
                    continue
                }
            if (applied == null) return PriorityStateSyncResult(metadataRequired)
            val page = applied.page
            metadataRequired = metadataRequired || applied.metadataRequired
            cursor = page.next_cursor
            if (page.end_of_stream) return PriorityStateSyncResult(metadataRequired)
        }
    }

    suspend fun reconcileRejected(rejected: List<OutboxRejectedMutation>) {
        reconcileRejectedOwners(rejected)
    }

    private suspend fun reconcileRejectedOwners(rejected: List<OutboxRejectedMutation>) {
        if (rejected.isEmpty()) return
        val owners =
            rejected
                .map { AndroidSyncOwnerRequest(it.ownerKind, it.ownerId) }
                .distinctBy { it.owner_kind to it.owner_id }
        withMetadataRetry("reconcile") {
            metadataPageMutex.withLock {
                val response = api.reconcile(owners)
                response.validate(owners)
                db.useWriterConnection { connection ->
                    connection.immediateTransaction {
                        db.outboxDao().completeAndDeleteAll(rejected.map(OutboxRejectedMutation::rowId))
                        val overlay = PendingMutationOverlay.capture(db.outboxDao().pendingRows())
                        val deletedAssets = mutableListOf<AndroidSyncAssetEntity>()
                        response.changes.forEach { applyThinState(it, deletedAssets) }
                        overlay.restore(db)
                    }
                }
            }
        }
        logger.info(
            event = "outbox_owners_reconciled",
            fields = mapOf("count" to owners.size.toString()),
        )
    }

    suspend fun prune() {
        prune(retentionProvider().validated(), sweepHeadlessContent = true)
    }

    private suspend fun syncMetadata(retention: AndroidSyncRetentionRequest) {
        while (true) {
            var state = dao.syncState()
            if (state == null) {
                beginBootstrap(retention)
                continue
            }
            try {
                when (state.mode) {
                    MODE_BOOTSTRAP -> runPages(state, state.retention(), bootstrap = true)
                    MODE_CHANGES -> {
                        runPages(state, retention, bootstrap = false)
                        state = requireNotNull(dao.syncState())
                        if (state.bootstrapRequired) {
                            beginBootstrap(retention)
                            continue
                        }
                        return
                    }
                    else -> error("unknown Android sync mode: ${state.mode}")
                }
            } catch (e: AndroidSyncHttpException) {
                if (!e.isSyncResetRequired) throw e
                beginBootstrap(retention)
            }
        }
    }

    private suspend fun beginBootstrap(retention: AndroidSyncRetentionRequest) {
        metadataPageMutex.withLock {
            db.useWriterConnection { connection ->
                connection.immediateTransaction {
                    dao.markHeadsUnseen()
                    dao.upsertSyncState(
                        AndroidSyncStateEntity(
                            mode = MODE_BOOTSTRAP,
                            cursor = "",
                            feedDays = retention.feedDays,
                            youtubeDays = retention.youtubeDays,
                            momentsDays = retention.momentsDays,
                            storyHours = retention.storyHours,
                        )
                    )
                }
            }
        }
    }

    private suspend fun runPages(
        initial: AndroidSyncStateEntity,
        retention: AndroidSyncRetentionRequest,
        bootstrap: Boolean,
    ) {
        var state = initial
        while (true) {
            val applied =
                withMetadataRetry(if (bootstrap) "bootstrap" else "changes") {
                    metadataPageMutex.withLock {
                        val page =
                            if (bootstrap) {
                                api.bootstrap(retention, state.cursor.ifEmpty { null })
                            } else {
                                api.changes(retention, state.cursor)
                            }
                        page.validate(state.cursor)
                        page to applyPage(state, page, retention, bootstrap)
                    }
                }
            val (page, deletedAssets) = applied
            deleteFiles(deletedAssets)
            if (page.end_of_stream) return
            yield()
            state = requireNotNull(dao.syncState())
        }
    }

    private suspend fun applyPage(
        state: AndroidSyncStateEntity,
        page: AndroidSyncPageResponse,
        retention: AndroidSyncRetentionRequest,
        bootstrap: Boolean,
    ): List<AndroidSyncAssetEntity> =
        db.useWriterConnection { connection ->
            connection.immediateTransaction {
                val deletedAssets = mutableListOf<AndroidSyncAssetEntity>()
                val pendingRows = db.outboxDao().pendingRows()
                val overlay = PendingMutationOverlay.capture(pendingRows)

                val selectionExpanded = !bootstrap && expandsSelection(page.changes)

                page.changes.filter(AndroidSyncChangeDto::isThinState).forEach { change ->
                    applyThinState(change, deletedAssets)
                }
                overlay.restore(db)

                val protectedContent =
                    if (page.changes.any { it.isPrimaryContent() && it.operation == OP_DELETE }) {
                        dao.protectedContentIds().toHashSet()
                    } else {
                        emptySet()
                    }
                val primaryChanges = page.changes.filter(AndroidSyncChangeDto::isPrimaryContent)
                val feedUpserts =
                    primaryChanges.filter { it.owner_kind == "feed" && it.operation == OP_UPSERT }
                if (feedUpserts.isNotEmpty()) {
                    db.feedItemDao().upsertCaptured(feedUpserts.map(AndroidSyncChangeDecoder::captureFeed))
                    dao.upsertHeads(feedUpserts.map(AndroidSyncChangeDto::toHead))
                }
                val videoUpserts =
                    primaryChanges.filter { it.owner_kind == "video" && it.operation == OP_UPSERT }
                if (videoUpserts.isNotEmpty()) applyVideoBatch(videoUpserts)
                primaryChanges.filterNot {
                    it.operation == OP_UPSERT && (it.owner_kind == "feed" || it.owner_kind == "video")
                }.forEach { change ->
                    applyPrimary(change, protectedContent, deletedAssets)
                }

                val retweetChanges = page.changes.filter { it.owner_kind == "retweet_sources" }
                val retweetUpserts = retweetChanges.filter { it.operation == OP_UPSERT }
                if (retweetUpserts.isNotEmpty()) {
                    val hashes = retweetUpserts.map(AndroidSyncChangeDto::owner_id)
                    db.retweetSourceDao().deleteForContentHashes(hashes)
                    val rows = retweetUpserts.flatMap(AndroidSyncChangeDecoder::retweetSources)
                    if (rows.isNotEmpty()) db.retweetSourceDao().upsert(rows)
                    dao.upsertHeads(retweetUpserts.map(AndroidSyncChangeDto::toHead))
                }
                retweetChanges.filter { it.operation == OP_DELETE }.forEach { change ->
                    applySecondary(change, emptySet(), emptySet(), false, deletedAssets)
                }

                val protectedChannels = emptySet<String>()
                val secondaryChanges =
                    page.changes
                    .filterNot {
                        it.isThinState() || it.isPrimaryContent() ||
                            it.owner_kind == "retweet_sources" || it.owner_kind == "asset"
                    }
                val channelUpserts =
                    secondaryChanges.filter {
                        it.owner_kind == "channel" && it.operation == OP_UPSERT
                    }
                if (channelUpserts.isNotEmpty()) applyChannelBatch(channelUpserts)
                secondaryChanges.filterNot {
                    it.owner_kind == "channel" && it.operation == OP_UPSERT
                }.forEach { change ->
                        applySecondary(change, protectedChannels, emptySet(), bootstrap, deletedAssets)
                    }

                val retainedAssetOwners = emptySet<String>()
                val assetChanges = page.changes.filter { it.owner_kind == "asset" }
                val assetUpserts = assetChanges.filter { it.operation == OP_UPSERT }
                if (assetUpserts.isNotEmpty()) {
                    val decoded = assetUpserts.map { it to AndroidSyncChangeDecoder.asset(it) }
                    if (decoded.isNotEmpty()) {
                        val existing =
                            dao.assets(decoded.map { (_, asset) -> asset.asset_id })
                                .associateBy(AndroidSyncAssetEntity::assetId)
                        val nextRows =
                            decoded.map { (_, asset) ->
                                asset.validate()
                                val previous = existing[asset.asset_id]
                                asset.toEntity(previous).also { next ->
                                    if (previous?.localPath != null && next.localPath == null) {
                                        deletedAssets += previous
                                    }
                                }
                            }
                        dao.upsertAssets(nextRows)
                        dao.upsertHeads(decoded.map { (change, _) -> change.toHead() })
                    }
                }
                assetChanges.filter { it.operation == OP_DELETE }.forEach { change ->
                    applySecondary(change, protectedChannels, retainedAssetOwners, bootstrap, deletedAssets)
                }

                val cleanupRequired =
                    state.cleanupRequired ||
                        (!bootstrap &&
                            page.changes.any { it.operation == OP_DELETE || it.replacesDependencies() })
                if (bootstrap) {
                    if (page.end_of_stream) {
                        sweepBootstrap(deletedAssets)
                        sweepHeadlessThinState()
                        overlay.restore(db)
                        cleanupOrphans(deletedAssets, sweepHeadlessContent = true)
                    }
                } else if (page.end_of_stream && cleanupRequired) {
                    cleanupOrphans(
                        deletedAssets,
                        sweepHeadlessContent = true,
                    )
                }

                val durableReplayRequired = dao.syncState()?.bootstrapRequired == true
                val nextState =
                    if (bootstrap && page.end_of_stream) {
                        state.copy(
                            mode = MODE_CHANGES,
                            cursor = page.next_cursor,
                            bootstrapRequired = durableReplayRequired,
                            cleanupRequired = false,
                        )
                    } else {
                        state.copy(
                            cursor = page.next_cursor,
                            feedDays = retention.feedDays,
                            youtubeDays = retention.youtubeDays,
                            momentsDays = retention.momentsDays,
                            storyHours = retention.storyHours,
                            bootstrapRequired =
                                state.bootstrapRequired || durableReplayRequired || selectionExpanded,
                            cleanupRequired = if (page.end_of_stream) false else cleanupRequired,
                        )
                    }
                if (nextState != state) dao.upsertSyncState(nextState)
                deletedAssets
            }
        }

    private suspend fun expandsSelection(changes: List<AndroidSyncChangeDto>): Boolean {
        val followHeads =
            if (changes.any { it.owner_kind == "channel_follow" }) {
                dao.headIds("channel_follow").toHashSet()
            } else {
                emptySet()
            }
        return changes.any { change ->
            change.isThinState() && expandsSelection(change, followHeads)
        }
    }

    private suspend fun expandsSelection(
        change: AndroidSyncChangeDto,
        followHeads: Set<String>,
    ): Boolean =
        when (change.owner_kind) {
            "channel_follow" ->
                change.operation == OP_UPSERT && change.owner_id !in followHeads
            "channel_setting" -> {
                val previous = db.channelSettingDao().getById(change.owner_id)?.includeReposts
                val next =
                    if (change.operation == OP_DELETE) null
                    else AndroidSyncChangeDecoder.channelSetting(change).includeReposts
                (previous == 0 && next != 0) || (previous == null && next == 1)
            }
            "setting" -> change.owner_id in SELECTION_SETTING_KEYS
            else -> false
        }

    private suspend fun markBootstrapRequired() {
        val state = dao.syncState() ?: return
        if (!state.bootstrapRequired) {
            dao.upsertSyncState(state.copy(bootstrapRequired = true))
        }
    }

    private suspend fun sweepBootstrap(deletedAssets: MutableList<AndroidSyncAssetEntity>) {
        dao.unseenTemporaryVideoIds().forEach { id ->
            db.videoDao().getById(id)?.let { purgeTemporaryVideo(it, deletedAssets) }
        }
        dao.unseenHeadIds("retweet_sources").chunked(PRUNE_BATCH_SIZE).forEach {
            db.retweetSourceDao().deleteForContentHashes(it)
        }
        dao.unseenHeadIds("feed_rank").chunked(PRUNE_BATCH_SIZE).forEach {
            db.feedRankDao().deleteForTweets(it)
        }
        while (true) {
            val staleAssets = dao.unseenUncachedAssets(PRUNE_BATCH_SIZE)
            if (staleAssets.isEmpty()) break
            deletedAssets += staleAssets
            dao.deleteAssets(staleAssets.map(AndroidSyncAssetEntity::assetId))
        }
        dao.deleteUnseenHeads()
    }

    private suspend fun sweepHeadlessThinState() {
        dao.deleteHeadlessFeedLikes()
        dao.deleteHeadlessBookmarks()
        dao.deleteHeadlessBookmarkCategories()
        dao.deleteHeadlessFeedSeen()
        dao.deleteHeadlessMomentViews()
        dao.deleteHeadlessWatchHistory()
        dao.deleteHeadlessMutedChannels()
        dao.deleteHeadlessChannelFollows()
        dao.deleteHeadlessChannelStars()
        dao.deleteHeadlessChannelSettings()
        dao.deleteHeadlessMomentsCursors()
    }

    private suspend fun applyThinState(
        change: AndroidSyncChangeDto,
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        if (change.operation == OP_DELETE) {
            deleteOwner(change.owner_kind, change.owner_id, deletedAssets = deletedAssets)
            return
        }

        when (change.owner_kind) {
            "feed_like" -> db.feedLikeDao().upsert(AndroidSyncChangeDecoder.feedLike(change))
            "bookmark" -> db.bookmarkDao().upsert(AndroidSyncChangeDecoder.bookmark(change))
            "bookmark_category" ->
                db.bookmarkCategoryDao().upsert(AndroidSyncChangeDecoder.bookmarkCategory(change))
            "feed_seen" -> db.feedSeenDao().upsert(AndroidSyncChangeDecoder.feedSeen(change))
            "moment_view" -> db.momentViewDao().upsert(AndroidSyncChangeDecoder.momentView(change))
            "watch_history" ->
                db.watchHistoryDao().upsert(AndroidSyncChangeDecoder.watchHistory(change))
            "muted_channel" -> {
                db.mutedChannelDao().upsert(AndroidSyncChangeDecoder.mutedChannel(change))
            }
            "channel_follow" -> {
                db.channelFollowDao().upsert(AndroidSyncChangeDecoder.channelFollow(change))
            }
            "channel_star" -> {
                db.channelStarDao().upsert(AndroidSyncChangeDecoder.channelStar(change))
            }
            "channel_setting" -> {
                db.channelSettingDao().upsert(AndroidSyncChangeDecoder.channelSetting(change))
            }
            "moments_cursor" ->
                db.momentsCursorDao()
                    .upsertIfNotOlder(AndroidSyncChangeDecoder.momentsCursor(change))
            "setting" -> {
                val value = AndroidSyncChangeDecoder.setting(change)
                if (change.owner_id in STORED_SERVER_SETTING_KEYS) {
                    db.preferenceDao().put(change.owner_id, value, serverNowMsProvider())
                }
            }
            else -> error("unknown thin Android sync owner: ${change.owner_kind}")
        }
        dao.upsertHead(change.toHead())
    }

    private suspend fun applyPrimary(
        change: AndroidSyncChangeDto,
        protectedContent: Set<String>,
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        if (change.operation == OP_DELETE) {
            deleteOwner(
                change.owner_kind,
                change.owner_id,
                protectedContent = protectedContent,
                deletedAssets = deletedAssets,
            )
            return
        }
        when (change.owner_kind) {
            "feed" -> applyFeed(change)
            "video" -> applyVideo(AndroidSyncChangeDecoder.video(change))
        }
        dao.upsertHead(change.toHead())
    }

    private suspend fun applySecondary(
        change: AndroidSyncChangeDto,
        protectedChannels: Set<String>,
        retainedAssetOwners: Set<String>,
        selectedSnapshot: Boolean,
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        if (change.owner_kind == "feed_rank_snapshot") {
            val rows =
                if (change.operation == OP_DELETE) emptyList()
                else AndroidSyncChangeDecoder.feedRankSnapshot(change).rows
            db.feedRankDao().replaceSnapshot(rows)
            dao.deleteHeadsByKind("feed_rank")
            if (change.operation == OP_DELETE) {
                dao.deleteHead(change.owner_kind, change.owner_id)
            } else {
                dao.upsertHead(change.toHead())
            }
            return
        }
        if (change.operation == OP_DELETE) {
            deleteOwner(
                change.owner_kind,
                change.owner_id,
                protectedChannels = protectedChannels,
                retainedAssetOwners = retainedAssetOwners,
                deletedAssets = deletedAssets,
            )
            return
        }

        val accepted =
            when (change.owner_kind) {
                "channel" -> {
                    if (!selectedSnapshot && change.owner_id !in protectedChannels) false
                    else {
                        applyChannelBundle(AndroidSyncChangeDecoder.channel(change))
                        true
                    }
                }
                "retweet_sources" -> {
                    if (!dao.hasContentHash(change.owner_id)) false
                    else {
                        replaceRetweetSources(change.owner_id, AndroidSyncChangeDecoder.retweetSources(change))
                        true
                    }
                }
                "feed_rank" -> {
                    if (!dao.hasFeed(change.owner_id)) false
                    else {
                        db.feedRankDao().upsert(listOf(AndroidSyncChangeDecoder.feedRank(change)))
                        true
                    }
                }
                "asset" -> {
                    val asset = AndroidSyncChangeDecoder.asset(change)
                    if (!selectedSnapshot && asset.owner_id !in retainedAssetOwners) false
                    else {
                        upsertAsset(asset, dao.asset(asset.asset_id), deletedAssets)
                        true
                    }
                }
                else -> error("unknown Android sync owner: ${change.owner_kind}")
            }
        if (accepted) dao.upsertHead(change.toHead())
    }

    private suspend fun applyFeed(change: AndroidSyncChangeDto) {
        db.feedItemDao().upsertCaptured(AndroidSyncChangeDecoder.captureFeed(change))
    }

    private suspend fun applyVideo(decoded: AndroidVideoUpsert) {
        db.videoDao().upsertCaptured(StoredVideo.from(decoded.item, decoded.ownerPayloadJson))
        val id = decoded.item.videoId
        db.videoCommentDao().deleteForVideo(id)
        db.videoRepostSourceDao().deleteForVideo(id)
        db.sponsorBlockSegmentDao().deleteForVideo(id)
        db.sponsorBlockCheckedDao().deleteForVideo(id)
        if (decoded.comments.isNotEmpty()) db.videoCommentDao().upsert(decoded.comments)
        if (decoded.repostSources.isNotEmpty()) db.videoRepostSourceDao().upsert(decoded.repostSources)
        if (decoded.sponsorBlockSegments.isNotEmpty())
            db.sponsorBlockSegmentDao().upsert(decoded.sponsorBlockSegments)
        decoded.sponsorBlockChecked?.let { db.sponsorBlockCheckedDao().upsert(it) }
    }

    private suspend fun applyVideoBatch(changes: List<AndroidSyncChangeDto>) {
        val rows = changes.map(AndroidSyncChangeDecoder::video)
        val videoIds = rows.map { it.item.videoId }
        db.videoDao().upsertCaptured(rows.map { StoredVideo.from(it.item, it.ownerPayloadJson) })
        db.videoCommentDao().deleteForVideos(videoIds)
        db.videoRepostSourceDao().deleteForVideos(videoIds)
        db.sponsorBlockSegmentDao().deleteForVideos(videoIds)
        db.sponsorBlockCheckedDao().deleteForVideos(videoIds)
        val comments = rows.flatMap { it.comments }
        val reposts = rows.flatMap { it.repostSources }
        val segments = rows.flatMap { it.sponsorBlockSegments }
        val checks = rows.mapNotNull { it.sponsorBlockChecked }
        if (comments.isNotEmpty()) db.videoCommentDao().upsert(comments)
        if (reposts.isNotEmpty()) db.videoRepostSourceDao().upsert(reposts)
        if (segments.isNotEmpty()) db.sponsorBlockSegmentDao().upsert(segments)
        if (checks.isNotEmpty()) db.sponsorBlockCheckedDao().upsert(checks)
        dao.upsertHeads(changes.map(AndroidSyncChangeDto::toHead))
    }

    private suspend fun applyChannelBundle(decoded: AndroidChannelUpsert) {
        decoded.channel?.let { db.channelDao().upsertCaptured(StoredChannel.from(it, decoded.ownerPayloadJson)) }
        if (decoded.profile == null) {
            decoded.channel?.let { db.channelProfileDao().delete(it.channelId) }
        } else {
            db.channelProfileDao().upsertCaptured(StoredChannelProfile.from(decoded.profile, decoded.ownerPayloadJson))
        }
    }

    private suspend fun applyChannelBatch(changes: List<AndroidSyncChangeDto>) {
        val rows = changes.map(AndroidSyncChangeDecoder::channel)
        val channels = rows.mapNotNull { row -> row.channel?.let { StoredChannel.from(it, row.ownerPayloadJson) } }
        val profiles = rows.mapNotNull { row -> row.profile?.let { StoredChannelProfile.from(it, row.ownerPayloadJson) } }
        val removedProfiles =
            rows.filter { it.channel != null && it.profile == null }
                .map { requireNotNull(it.channel).channelId }
        if (channels.isNotEmpty()) db.channelDao().upsertCaptured(channels)
        if (removedProfiles.isNotEmpty()) db.channelProfileDao().deleteByIds(removedProfiles)
        if (profiles.isNotEmpty()) db.channelProfileDao().upsertCaptured(profiles)
        dao.upsertHeads(changes.map(AndroidSyncChangeDto::toHead))
    }

    private suspend fun replaceRetweetSources(
        contentHash: String,
        rows: List<com.screwy.igloo.data.entity.RetweetSourceEntity>,
    ) {
        db.retweetSourceDao().deleteForContentHash(contentHash)
        if (rows.isNotEmpty()) db.retweetSourceDao().upsert(rows)
    }

    private suspend fun upsertAsset(
        asset: AndroidSyncAssetDto,
        existing: AndroidSyncAssetEntity?,
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        asset.validate()
        val next = asset.toEntity(existing)
        if (existing?.localPath != null && next.localPath == null) deletedAssets += existing
        dao.upsertAsset(next)
    }

    private suspend fun removeAndroidLocalCursorHead(head: AndroidSyncHeadEntity): Boolean {
        if (head.ownerKind != "moments_cursor" || head.ownerId != "stories") return false
        dao.deleteHead(head.ownerKind, head.ownerId)
        return true
    }

    private suspend fun deleteOwner(
        ownerKind: String,
        ownerId: String,
        protectedContent: Set<String> = emptySet(),
        protectedChannels: Set<String> = emptySet(),
        retainedAssetOwners: Set<String> = emptySet(),
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        when (ownerKind) {
            "feed_like" -> db.feedLikeDao().delete(ownerId)
            "bookmark" -> db.bookmarkDao().delete(ownerId)
            "bookmark_category" ->
                db.bookmarkCategoryDao().delete(ownerId.toLongOrNull() ?: error("invalid bookmark category id"))
            "feed_seen" -> db.feedSeenDao().delete(ownerId)
            "moment_view" -> db.momentViewDao().delete(ownerId)
            "watch_history" -> db.watchHistoryDao().delete(ownerId)
            "muted_channel" -> db.mutedChannelDao().delete(ownerId)
            "channel_follow" -> db.channelFollowDao().delete(ownerId)
            "channel_star" -> db.channelStarDao().delete(ownerId)
            "channel_setting" -> db.channelSettingDao().delete(ownerId)
            "moments_cursor" -> db.momentsCursorDao().delete(ownerId)
            "setting" -> if (ownerId in STORED_SERVER_SETTING_KEYS) {
                db.preferenceDao().delete(ownerId)
            }
            "feed" -> if (ownerId !in protectedContent) db.feedItemDao().deleteByIds(listOf(ownerId))
            "video" -> {
                val video = db.videoDao().getById(ownerId)
                if (video?.isTemp == true) {
                    // A temporary web download is server-owned. Its tombstone must win over
                    // ordinary protection so no Android row tied to that video survives after
                    // the server prunes it.
                    purgeTemporaryVideo(video, deletedAssets)
                } else if (ownerId !in protectedContent) {
                    db.videoDao().deleteByIds(listOf(ownerId))
                    db.offlineVideoDownloadDao().delete(ownerId)
                }
            }
            "channel" -> if (ownerId !in protectedChannels) {
                db.channelDao().deleteByIds(listOf(ownerId))
                db.channelProfileDao().delete(ownerId)
            }
            "retweet_sources" -> db.retweetSourceDao().deleteForContentHash(ownerId)
            "feed_rank" -> db.feedRankDao().deleteForTweets(listOf(ownerId))
            "asset" -> {
                val row = dao.asset(ownerId)
                val retained =
                    row?.localPath != null &&
                        (row.ownerId in retainedAssetOwners || dao.isAssetOwnerRetained(row.ownerId))
                if (!retained) {
                    if (row != null) deletedAssets += row
                    dao.deleteAsset(ownerId)
                }
            }
            else -> error("unknown Android sync owner: $ownerKind")
        }
        dao.deleteHead(ownerKind, ownerId)
    }

    private suspend fun purgeTemporaryVideo(
        video: VideoEntity,
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
    ) {
        val videoId = video.videoId
        val assets = dao.assetsForOwner(video.ownerKind, videoId)
        if (assets.isNotEmpty()) {
            deletedAssets += assets
            dao.deleteAssets(assets.map(AndroidSyncAssetEntity::assetId))
        }

        db.videoCommentDao().deleteForVideo(videoId)
        db.videoRepostSourceDao().deleteForVideo(videoId)
        db.sponsorBlockSegmentDao().deleteForVideo(videoId)
        db.sponsorBlockCheckedDao().deleteForVideo(videoId)
        db.feedLikeDao().delete(videoId)
        db.bookmarkDao().delete(videoId)
        db.feedSeenDao().delete(videoId)
        db.momentViewDao().delete(videoId)
        db.watchHistoryDao().delete(videoId)
        db.momentsCursorDao().deleteForVideo(videoId)
        db.feedRankDao().deleteForTweets(listOf(videoId))
        db.outboxDao().deleteForItemId(videoId)
        db.offlineVideoDownloadDao().delete(videoId)
        db.videoDao().deleteByIds(listOf(videoId))
        dao.deleteHeadsForOwnerId(videoId)
    }

    private suspend fun prune(
        retention: AndroidSyncRetentionRequest,
        sweepHeadlessContent: Boolean,
    ) {
        val deleted =
            db.useWriterConnection { connection ->
                connection.immediateTransaction {
                    val now = serverNowMsProvider()
                    val expired =
                        dao.expiredHeads(
                            retention.feedDays,
                            now - retention.feedDays.daysMs(),
                            retention.youtubeDays,
                            now - retention.youtubeDays.daysMs(),
                            retention.momentsDays,
                            now - retention.momentsDays.daysMs(),
                            retention.storyHours,
                            now - retention.storyHours.hoursMs(),
                        )
                    val deletedAssets = mutableListOf<AndroidSyncAssetEntity>()

                    if (expired.isNotEmpty()) {
                        val protectedContent = dao.protectedContentIds().toHashSet()
                        val protectedChannels = dao.protectedChannelIds().toHashSet()
                        val retainedAssetOwners = dao.retainedAssetOwnerIds().toHashSet()
                        expired.forEach { head ->
                            if (removeAndroidLocalCursorHead(head)) return@forEach
                            deleteOwner(
                                ownerKind = head.ownerKind,
                                ownerId = head.ownerId,
                                protectedContent = protectedContent,
                                protectedChannels = protectedChannels,
                                retainedAssetOwners = retainedAssetOwners,
                                deletedAssets = deletedAssets,
                            )
                        }
                    }
                    val expiredPrimaryAssets =
                        dao.expiredAutomaticYoutubeVideoPrimaryAssets(youtubeCutoffMs(retention)) +
                            dao.expiredAutomaticMomentPrimaryAssets(momentsCutoffMs(retention))
                    if (expiredPrimaryAssets.isNotEmpty()) {
                        dao.resetVerifiedLocalPaths(expiredPrimaryAssets.map(AndroidSyncAssetEntity::assetId))
                        deletedAssets += expiredPrimaryAssets
                    }
                    if (expired.isNotEmpty() || sweepHeadlessContent) {
                        cleanupOrphans(deletedAssets, sweepHeadlessContent)
                    }
                    dao.syncState()
                        ?.takeIf {
                            it.mode == MODE_CHANGES &&
                                (it.feedDays != retention.feedDays ||
                                    it.youtubeDays != retention.youtubeDays ||
                                    it.momentsDays != retention.momentsDays ||
                                    it.storyHours != retention.storyHours)
                        }
                        ?.let {
                        dao.upsertSyncState(
                            it.copy(
                                feedDays = retention.feedDays,
                                youtubeDays = retention.youtubeDays,
                                momentsDays = retention.momentsDays,
                                storyHours = retention.storyHours,
                            )
                        )
                    }
                    deletedAssets
                }
            }
        deleteFiles(deleted)
    }

    private suspend fun cleanupOrphans(
        deletedAssets: MutableList<AndroidSyncAssetEntity>,
        sweepHeadlessContent: Boolean,
    ) {
        if (sweepHeadlessContent) {
            val protectedContent = dao.protectedContentIds().toHashSet()
            deleteHeadlessContent("feed", db.feedItemDao().allIds(), protectedContent) {
                db.feedItemDao().deleteByIds(it)
            }
            deleteHeadlessContent("video", db.videoDao().allIds(), protectedContent) {
                db.videoDao().deleteByIds(it)
            }
        }

        db.videoCommentDao().deleteOrphans()
        db.videoRepostSourceDao().deleteOrphans()
        db.sponsorBlockSegmentDao().deleteOrphans()
        db.sponsorBlockCheckedDao().deleteOrphans()
        db.retweetSourceDao().deleteOrphans()
        db.feedRankDao().deleteOrphans()
        db.offlineVideoDownloadDao().deleteMissingVideos()

        val protectedChannels = dao.protectedChannelIds().toHashSet()
        db.channelDao().allIds().filterNot(protectedChannels::contains).chunked(PRUNE_BATCH_SIZE).forEach {
            db.channelDao().deleteByIds(it)
        }
        db.channelProfileDao().deleteUnreferenced()

        val retainedAssetOwners = dao.retainedAssetOwnerIds().toHashSet()
        val orphanAssets = dao.allAssets().filterNot { it.ownerId in retainedAssetOwners }
        if (orphanAssets.isNotEmpty()) {
            deletedAssets += orphanAssets
            orphanAssets.map(AndroidSyncAssetEntity::assetId).chunked(PRUNE_BATCH_SIZE).forEach {
                dao.deleteAssets(it)
            }
        }
        dao.deleteOrphanHeads()
    }

    private suspend fun deleteHeadlessContent(
        ownerKind: String,
        ids: List<String>,
        protectedContent: Set<String>,
        delete: suspend (List<String>) -> Unit,
    ) {
        val heads = dao.headIds(ownerKind).toHashSet()
        ids.filterNot { it in heads || it in protectedContent }
            .chunked(PRUNE_BATCH_SIZE)
            .forEach { delete(it) }
    }

    private suspend fun deleteFiles(rows: List<AndroidSyncAssetEntity>) {
        if (rows.isEmpty()) return
        assetDrainer.deleteFilesForAssets(rows)
    }

    private suspend fun requireChangesState(): AndroidSyncStateEntity =
        requireNotNull(dao.syncState()).also {
            check(it.mode == MODE_CHANGES && it.cursor.isNotBlank()) { "Android sync cursor is not ready" }
        }

    private fun youtubeCutoffMs(retention: AndroidSyncRetentionRequest): Long =
        if (retention.youtubeDays <= 0) Long.MAX_VALUE
        else serverNowMsProvider() - retention.youtubeDays.daysMs()

    private fun momentsCutoffMs(retention: AndroidSyncRetentionRequest): Long =
        if (retention.momentsDays <= 0) Long.MAX_VALUE
        else serverNowMsProvider() - retention.momentsDays.daysMs()

    private suspend fun <T> withMetadataRetry(label: String, block: suspend () -> T): T {
        var failures = 0
        while (true) {
            try {
                return block()
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (e.isTerminalMetadataFailure()) throw e
                if (e.isLikelyTransportFailure()) reachability.downgrade()
                failures++
                if (failures > metadataRetryDelaysMs.size) throw e
                logger.info(
                    event = "android_sync_metadata_retry",
                    fields = mapOf("label" to label, "attempt" to failures),
                )
                delay(metadataRetryDelaysMs[failures - 1])
            }
        }
    }

    private companion object {
        const val MODE_BOOTSTRAP = "bootstrap"
        const val MODE_CHANGES = "changes"
        const val PRIORITY_STATE_CURSOR_KEY = "android_sync_priority_state_cursor"
        const val OP_UPSERT = "upsert"
        const val OP_DELETE = "delete"
        const val PRUNE_BATCH_SIZE = 400
        val METADATA_RETRY_DELAYS_MS = listOf(1_000L, 5_000L, 15_000L)
        val STORED_SERVER_SETTING_KEYS =
            setOf(
                PreferencesRepo.Keys.X_ACCOUNT_REGION_ENABLED,
                PreferencesRepo.Keys.X_COMMUNITY_NOTES_ENABLED,
                PreferencesRepo.Keys.MOMENTS_INCLUDE_REPOSTS_DEFAULT,
                PreferencesRepo.Keys.INSTAGRAM_INCLUDE_TAGGED_DEFAULT,
            )
        val SELECTION_SETTING_KEYS =
            setOf(
                "moments_include_reposts_default",
                "instagram_include_tagged_default",
                "include_reposts_default",
            )
        val PRIORITY_STATE_OWNER_KINDS =
            setOf(
                "feed_like",
                "bookmark",
                "bookmark_category",
                "moment_view",
                "watch_history",
                "muted_channel",
                "channel_follow",
                "channel_star",
                "channel_setting",
                "moments_cursor",
            )
    }
}

private data class PriorityPageResult(
    val page: AndroidSyncPageResponse,
    val metadataRequired: Boolean,
)

internal fun Throwable.isLikelyTransportFailure(): Boolean {
    generateSequence(this) { it.cause }.forEach { cause ->
        if (cause is AndroidSyncHttpException && cause.downgradesReachability) return true
        if (cause is IOException) return true
        val name = cause::class.simpleName.orEmpty()
        if (name in setOf("ConnectTimeoutException", "SocketTimeoutException", "HttpRequestTimeoutException")) {
            return true
        }
        val message = cause.message?.lowercase().orEmpty()
        if (
            message.contains("failed to connect") ||
                message.contains("socket failed") ||
                message.contains("unable to resolve host") ||
                message.contains("timeout") ||
                message.contains("connection reset") ||
                message.contains("socket closed")
        ) {
            return true
        }
    }
    return false
}

private fun Throwable.isTerminalMetadataFailure(): Boolean =
    generateSequence(this) { it.cause }.any { cause ->
        cause is AndroidSyncDecodeException ||
            (cause is AndroidSyncHttpException && !cause.isTransient)
    }

private fun AndroidSyncPageResponse.validate(previousCursor: String) {
    require(next_cursor.isNotBlank()) { "blank Android sync cursor" }
    if (!end_of_stream) require(next_cursor != previousCursor) { "Android sync cursor stalled" }
    require(changes.map { it.owner_kind to it.owner_id }.toSet().size == changes.size) {
        "duplicate Android sync owner in page"
    }
    changes.forEach(AndroidSyncChangeDto::validate)
}

private fun AndroidSyncReconcileResponse.validate(owners: List<AndroidSyncOwnerRequest>) {
    val expected = owners.map { it.owner_kind to it.owner_id }.toSet()
    require(changes.size == expected.size) { "reconciliation did not return every owner" }
    require(changes.map { it.owner_kind to it.owner_id }.toSet() == expected) {
        "reconciliation returned different owners"
    }
    require(changes.all(AndroidSyncChangeDto::isThinState)) {
        "reconciliation returned a non-state owner"
    }
    changes.forEach(AndroidSyncChangeDto::validate)
}

private fun AndroidSyncChangeDto.validate() {
    require(owner_kind in OWNER_KINDS && owner_id.isNotBlank()) { "invalid Android sync owner" }
    require(operation == "upsert" || operation == "delete") { "invalid Android sync operation" }
    require(retention_bucket in RETENTION_BUCKETS && retain_at_ms >= 0) { "invalid Android sync retention" }
    require((operation == "upsert") == (payload != null)) { "Android sync payload does not match operation" }
}

private fun AndroidSyncChangeDto.isThinState(): Boolean = owner_kind in THIN_OWNER_KINDS

private fun AndroidSyncChangeDto.isPrimaryContent(): Boolean = owner_kind == "feed" || owner_kind == "video"

private fun AndroidSyncChangeDto.protectsContent(): Boolean =
    operation == "upsert" && (owner_kind == "feed_like" || owner_kind == "bookmark")

private fun AndroidSyncChangeDto.replacesDependencies(): Boolean =
    operation == "upsert" && owner_kind in DEPENDENCY_REPLACING_OWNER_KINDS

private fun AndroidSyncChangeDto.toHead() =
    AndroidSyncHeadEntity(owner_kind, owner_id, retention_bucket, retain_at_ms)

private fun AndroidSyncRetentionRequest.validated(): AndroidSyncRetentionRequest = also {
    require(feedDays >= 0 && youtubeDays >= 0 && momentsDays >= 0 && storyHours >= 0) {
        "negative Android retention"
    }
}

private fun AndroidSyncStateEntity.retention() =
    AndroidSyncRetentionRequest(feedDays, youtubeDays, momentsDays, storyHours)

private fun Int.daysMs(): Long = toLong() * 86_400_000L

private fun Int.hoursMs(): Long = toLong() * 3_600_000L

private fun AndroidSyncAssetDto.toEntity(existing: AndroidSyncAssetEntity?): AndroidSyncAssetEntity {
    val readyContentType = content_type.ifBlank { null }
    val unchanged =
        state == "ready" &&
            existing?.revision == revision &&
            existing.sizeBytes == size_bytes &&
            existing.contentType == readyContentType
    val keepVerified = unchanged || state == "server_missing"
    return AndroidSyncAssetEntity(
        assetId = asset_id,
        assetKind = asset_kind,
        mediaIndex = media_index,
        ownerId = owner_id,
        ownerKind = owner_kind,
        bucket = bucket,
        contentType = readyContentType,
        sizeBytes = size_bytes,
        revision = revision,
        subtitleIsAuto = is_auto ?: true,
        state = state,
        transferRequired = transfer_required,
        localPath = existing?.localPath.takeIf { keepVerified },
        verifiedAtMs = existing?.verifiedAtMs.takeIf { keepVerified },
        nextAttemptAtMs = existing?.nextAttemptAtMs?.takeIf { unchanged } ?: 0,
    )
}

internal fun AndroidSyncAssetDto.validate() {
    require(asset_id.isNotBlank() && asset_kind.isNotBlank() && revision > 0) {
        "invalid asset identity"
    }
    require(owner_id.isNotBlank() && owner_kind.isNotBlank() && bucket.isNotBlank()) {
        "asset owner is incomplete"
    }
    require(media_index >= 0) { "negative asset media index" }
    require(asset_kind != "subtitle" || is_auto != null) { "subtitle source kind is missing" }
    when (state) {
        "ready" ->
            require(size_bytes > 0L && content_type.isNotBlank()) {
                "ready asset has invalid transfer metadata"
            }
        "server_missing" ->
            require(size_bytes == 0L && content_type.isBlank()) {
                "missing asset carries ready metadata"
            }
        else -> error("unknown asset state: $state")
    }
}

private val OWNER_KINDS =
    setOf(
        "feed",
        "video",
        "channel",
        "retweet_sources",
        "feed_rank",
        "feed_rank_snapshot",
        "asset",
        "feed_like",
        "bookmark",
        "bookmark_category",
        "feed_seen",
        "moment_view",
        "watch_history",
        "muted_channel",
        "channel_follow",
        "channel_star",
        "channel_setting",
        "moments_cursor",
        "setting",
    )

private val THIN_OWNER_KINDS =
    setOf(
        "feed_like",
        "bookmark",
        "bookmark_category",
        "feed_seen",
        "moment_view",
        "watch_history",
        "muted_channel",
        "channel_follow",
        "channel_star",
        "channel_setting",
        "moments_cursor",
        "setting",
    )

private val DEPENDENCY_REPLACING_OWNER_KINDS = setOf("feed", "video", "retweet_sources")

private val RETENTION_BUCKETS = setOf("", "feed", "youtube", "moments", "story")
