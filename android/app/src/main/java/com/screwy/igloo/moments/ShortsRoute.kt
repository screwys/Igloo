package com.screwy.igloo.moments

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.lifecycle.compose.LocalLifecycleOwner
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.navigation.NavController
import com.screwy.igloo.data.PreferencesRepo
import com.screwy.igloo.ui.UiStateSwitch
import com.screwy.igloo.ui.component.BookmarkSheet
import com.screwy.igloo.ui.component.MomentActionSheet
import com.screwy.igloo.ui.component.rememberMomentDownload
import com.screwy.igloo.ui.component.MomentsPlayer
import com.screwy.igloo.ui.component.sharePlainText
import com.screwy.igloo.ui.nav.IglooNavigationSource
import com.screwy.igloo.ui.nav.rememberIglooNavigator
import com.screwy.igloo.ui.nav.RouteRegistry
import kotlinx.coroutines.launch
import org.koin.androidx.compose.koinViewModel
import org.koin.compose.koinInject
import org.koin.core.parameter.parametersOf

@Composable
fun ShortsRoute(
    playlistType: String,
    playlistId: String,
    videoId: String,
    initialSelectionExplicit: Boolean,
    navController: NavController,
    modifier: Modifier = Modifier,
) {
    val spec = remember(playlistType, playlistId) {
        ShortsPlaylistSpec.decode(playlistType, playlistId) ?: ShortsPlaylistSpec.allMoments()
    }
    val vm: ShortsRouteViewModel = koinViewModel(
        parameters = { parametersOf(spec, videoId, initialSelectionExplicit) },
    )
    val lifecycleOwner = LocalLifecycleOwner.current
    LaunchedEffect(vm) {
        vm.consumePendingInitialMomentsSelection()
    }
    val items by vm.items.collectAsStateWithLifecycle()
    val startSelection by vm.startSelection.collectAsStateWithLifecycle()
    val uiState by vm.uiState.collectAsStateWithLifecycle()
    val autoplayEnabled by vm.autoplayEnabled.collectAsStateWithLifecycle()
    val muted by vm.muted.collectAsStateWithLifecycle()
    val pendingBookmark by vm.pendingBookmark.collectAsStateWithLifecycle()
    val pendingMomentActions by vm.pendingMomentActions.collectAsStateWithLifecycle()
    val categories by vm.bookmarkCategories.collectAsStateWithLifecycle()
    val storyChannels by vm.storyChannels.collectAsStateWithLifecycle()
    val liveDirectory: TikTokLives = koinInject()
    val lives by liveDirectory.current.collectAsStateWithLifecycle()
    val prefs: PreferencesRepo = koinInject()
    val useEmbedFriendlyShareLinks by remember(prefs) { prefs.shareEmbedFriendlyLinks() }
        .collectAsStateWithLifecycle(initialValue = PreferencesRepo.Defaults.SHARE_EMBED_FRIENDLY_LINKS)
    var showStoryTray by remember { mutableStateOf(false) }
    var playbackSpeed by rememberSaveable { mutableStateOf(1f) }
    var subtitlesVisible by rememberSaveable { mutableStateOf(false) }
    val navigator = rememberIglooNavigator(navController)
    val context = LocalContext.current
    val downloadMoment = rememberMomentDownload()
    val activeMomentsTab = when (spec.type) {
        ShortsPlaylistType.Moments -> "following"
        ShortsPlaylistType.AllMoments -> "all"
        else -> null
    }
    val storyPlaybackMode = spec.type == ShortsPlaylistType.Story || spec.type == ShortsPlaylistType.StoryTray

    Box(
        modifier = modifier
            .fillMaxSize()
            .background(Color.Black),
    ) {
        UiStateSwitch(state = uiState, modifier = Modifier.fillMaxSize()) {
            MomentsPlayer(
                playbackSpeed = playbackSpeed,
                subtitlesVisible = subtitlesVisible,
                onToggleSubtitles = { subtitlesVisible = !subtitlesVisible },
                items = items,
                startIndex = startSelection.index,
                startVideoId = startSelection.videoId,
                autoSwipeDefault = autoplayEnabled,
                muteDefault = muted,
                onAutoSwipeChanged = vm::setAutoplayEnabled,
                onMuteChanged = vm::setMuted,
                onIndexChange = vm::onIndexChange,
                onViewEvent = vm::onViewEvent,
                onChannelClick = { cid ->
                    navigator.openChannel(cid, IglooNavigationSource.Moments)
                },
                onStoryClick = { cid, firstVideoId ->
                    navigator.openShorts(
                        playlistType = ShortsPlaylistType.Story.routeValue,
                        playlistId = cid,
                        videoId = firstVideoId,
                        source = IglooNavigationSource.Moments,
                    )
                },
                onLiveClick = { navController.navigate(RouteRegistry.tiktokLiveRoute(it)) },
                onBookmarkToggle = vm::toggleBookmark,
                onRequestBookmarkSheet = vm::requestBookmarkSheet,
                onFollowChannel = vm::followChannel,
                onUnfollowChannel = vm::unfollowChannel,
                onRequestMomentActions = vm::requestMomentActions,
                onShare = { item ->
                    sharePlainText(context, item.canonicalUrl, useEmbedFriendlyShareLinks)
                },
                onMentionClick = vm::resolveMentionAndNavigate,
                onSwipeLeftToChannel = { cid ->
                    navigator.openChannel(cid, IglooNavigationSource.Moments)
                },
                onOpenAllMomentsGrid = { navController.popBackStack() },
                onEndReached = {
                    if (storyPlaybackMode) {
                        navController.popBackStack()
                    }
                },
                forceAutoSwipe = storyPlaybackMode,
                exitOnEnd = storyPlaybackMode,
                storyCrossProfileAdvance = spec.type == ShortsPlaylistType.StoryTray,
                activeTab = activeMomentsTab,
                onTabSelected = if (activeMomentsTab == null) {
                    null
                } else {
                    { tab ->
                        if (tab == "stories") {
                            showStoryTray = true
                        } else {
                            val nextType = if (tab == "following") {
                                ShortsPlaylistType.Moments.routeValue
                            } else {
                                ShortsPlaylistType.AllMoments.routeValue
                            }
                            navigator.openShorts(
                                playlistType = nextType,
                                playlistId = ShortsPlaylistSpec.RootPlaylistId,
                                videoId = startSelection.videoId.ifBlank { videoId },
                                source = IglooNavigationSource.Moments,
                                explicitInitialSelection = false,
                            )
                        }
                    }
                },
                chromeVisible = pendingMomentActions == null,
                modifier = Modifier.fillMaxSize(),
            )
        }
        StoryTray(
            visible = showStoryTray,
            rows = lives.map { it.toStoryTrayItem() } + storyChannels.map { it.toStoryTrayItem() },
            onLiveClick = {
                showStoryTray = false
                navController.navigate(RouteRegistry.tiktokLiveRoute(it))
            },
            onDismiss = { showStoryTray = false },
            onStoryClick = { _, firstVideoId ->
                showStoryTray = false
                navigator.openShorts(
                    playlistType = ShortsPlaylistType.StoryTray.routeValue,
                    playlistId = ShortsPlaylistSpec.RootPlaylistId,
                    videoId = firstVideoId,
                    source = IglooNavigationSource.Moments,
                )
            },
            modifier = Modifier.align(Alignment.CenterEnd),
        )
    }

    pendingBookmark?.let { target ->
        BookmarkSheet(
            target = target,
            categories = categories,
            onConfirm = vm::confirmBookmark,
            onRemove = vm::removePendingBookmark,
            onDismiss = vm::dismissBookmarkSheet,
            onCreateCategory = vm::createCategory,
        )
    }
    pendingMomentActions?.let { item ->
        MomentActionSheet(
            onDownload = downloadMoment,
            item = item,
            playbackSpeed = playbackSpeed,
            subtitlesVisible = subtitlesVisible,
            onToggleSubtitles = { subtitlesVisible = !subtitlesVisible },
            onPlaybackSpeedChanged = { playbackSpeed = it },
            onDismissRequest = vm::dismissMomentActions,
            onRepostsEnabledChanged = vm::setRepostsEnabled,
            onChannelMutedChanged = vm::setChannelMuted,
            onUnfollowChannel = vm::unfollowChannel,
            onShare = { item ->
                sharePlainText(context, item.canonicalUrl, useEmbedFriendlyShareLinks)
            },
            onVisitChannel = { cid ->
                navigator.openChannel(cid, IglooNavigationSource.Moments)
            },
        )
    }
}
