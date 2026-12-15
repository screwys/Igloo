package com.screwy.igloo.player

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.media3.common.util.UnstableApi
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.ui.PlayerView
import coil3.compose.AsyncImage
import com.screwy.igloo.data.entity.SponsorBlockSegmentEntity
import com.screwy.igloo.media.MediaUri
import com.screwy.igloo.ui.component.createComposePlayerView
import com.screwy.igloo.ui.component.rememberRemoteImageModel
import com.screwy.igloo.ui.theme.iglooColors
import kotlinx.coroutines.delay

internal enum class PlayerSurfaceMode {
    Inline,
    Fullscreen,
}

internal data class PlayerLevelFeedback(
    val label: String,
    val level: Float,
    val nonce: Long,
)

@Composable
internal fun PlayerSurface(
    mode: PlayerSurfaceMode,
    player: ExoPlayer,
    posterUri: MediaUri,
    streamUri: MediaUri,
    title: String,
    onBack: () -> Unit,
    onPreviousVideo: (() -> Unit)?,
    onNextVideo: (() -> Unit)?,
    segments: List<SponsorBlockSegmentEntity>,
    chapters: List<VideoChapter> = emptyList(),
    showSubtitles: Boolean,
    onToggleSubtitles: (() -> Unit)?,
    onToggleFullscreen: () -> Unit,
    onEnterPictureInPicture: (() -> Unit)?,
    controlsVisible: Boolean,
    onControlsVisibleChange: (Boolean) -> Unit,
    previewSpritePath: String?,
    previewTrackJsonPath: String?,
    subtitlePath: String?,
    currentPositionMs: () -> Long,
    sponsorBlockSkipSegment: SponsorBlockUiSegment?,
    sponsorBlockAutoSkipMessage: String?,
    onSkipSponsorBlock: (SponsorBlockUiSegment) -> Unit,
    levelFeedback: PlayerLevelFeedback?,
    onBrightnessChange: (Float) -> Unit,
    onVolumeChange: (Float) -> Unit,
    modifier: Modifier = Modifier,
    onPlayInBackground: (() -> Unit)? = null,
    onToggleChat: (() -> Unit)? = null,
    chatVisible: Boolean = false,
    onRefresh: (() -> Unit)? = null,
) {
    val fullscreen = mode == PlayerSurfaceMode.Fullscreen
    val subtitleBottomPadding = playerSubtitleBottomPaddingDp(fullscreen, controlsVisible).dp
    val sponsorBlockBottomPadding = if (fullscreen) 72.dp else 56.dp
    var seekFeedback by remember(player) { mutableStateOf<PlayerSeekDirection?>(null) }
    var gestureScrubTargetMs by remember(player) { mutableStateOf<Long?>(null) }
    var gestureScrubCompleteNonce by remember(player) { mutableStateOf(0L) }
    var gestureScrubbing by remember(player) { mutableStateOf(false) }

    LaunchedEffect(seekFeedback) {
        if (seekFeedback != null) {
            delay(600L)
            seekFeedback = null
        }
    }

    LaunchedEffect(gestureScrubCompleteNonce) {
        if (gestureScrubCompleteNonce > 0L) {
            delay(600L)
            if (!gestureScrubbing) gestureScrubTargetMs = null
        }
    }

    Box(
        modifier = modifier.background(Color.Black),
    ) {
        PlayerPoster(thumbnailUri = posterUri, modifier = Modifier.fillMaxSize())
        if (streamUri !is MediaUri.Missing) {
            VideoSurface(
                player = player,
                onTap = { onControlsVisibleChange(!controlsVisible) },
                modifier = Modifier.fillMaxSize(),
            )
        }
        PlayerGestures(
            player = player,
            modifier = Modifier.fillMaxSize(),
            onTap = { onControlsVisibleChange(!controlsVisible) },
            onScrubStart = {
                gestureScrubbing = true
                gestureScrubTargetMs = player.currentPosition.coerceAtLeast(0L)
                onControlsVisibleChange(true)
            },
            onScrubUpdate = { targetMs ->
                gestureScrubTargetMs = targetMs
                onControlsVisibleChange(true)
            },
            onScrubEnd = { targetMs ->
                gestureScrubbing = false
                gestureScrubTargetMs = targetMs
                gestureScrubCompleteNonce += 1L
                onControlsVisibleChange(true)
            },
            onScrubCancel = {
                gestureScrubbing = false
                gestureScrubTargetMs = null
            },
            onSeek = { seekFeedback = it },
            onBrightnessChange = onBrightnessChange,
            onVolumeChange = onVolumeChange,
            swipeGesturesEnabled = fullscreen,
        )
        PlayerOverlay(
            player = player,
            title = title,
            onBack = onBack,
            onPreviousVideo = onPreviousVideo,
            onNextVideo = onNextVideo,
            segments = segments,
            chapters = chapters,
            showSubtitles = showSubtitles,
            onToggleSubtitles = onToggleSubtitles,
            isFullscreen = fullscreen,
            onToggleFullscreen = onToggleFullscreen,
            onEnterPictureInPicture = onEnterPictureInPicture,
            onPlayInBackground = onPlayInBackground,
            onToggleChat = onToggleChat,
            chatVisible = chatVisible,
            onRefresh = onRefresh,
            controlsVisible = controlsVisible,
            onControlsVisibleChange = onControlsVisibleChange,
            previewSpritePath = previewSpritePath,
            previewTrackJsonPath = previewTrackJsonPath,
            modifier = Modifier.fillMaxSize(),
        )
        SubtitleOverlay(
            subtitlePath = subtitlePath,
            currentPositionMs = currentPositionMs,
            modifier = Modifier.align(Alignment.BottomCenter).fillMaxWidth(),
            visible = showSubtitles,
            bottomPadding = subtitleBottomPadding,
        )
        SponsorBlockSkipButton(
            segment = sponsorBlockSkipSegment,
            bottomPadding = sponsorBlockBottomPadding,
            onSkip = onSkipSponsorBlock,
            modifier = Modifier.align(Alignment.BottomEnd),
        )
        SponsorBlockAutoSkipNotification(
            message = sponsorBlockAutoSkipMessage,
            bottomPadding = sponsorBlockBottomPadding,
            modifier = Modifier.align(Alignment.BottomCenter),
        )
        gestureScrubTargetMs?.let { targetMs ->
            SeekPreview(
                targetMs = targetMs,
                visible = true,
                chapterTitle = chapterAt(chapters, targetMs)?.title,
                previewSpritePath = previewSpritePath,
                previewTrackJsonPath = previewTrackJsonPath,
                modifier = Modifier.align(Alignment.Center),
            )
        }
        PlayerLevelFeedbackOverlay(
            feedback = levelFeedback,
            modifier = Modifier.align(Alignment.Center),
        )
        PlayerSeekFeedbackOverlay(
            direction = seekFeedback,
            modifier =
                Modifier.align(
                    if (seekFeedback == PlayerSeekDirection.Back) {
                        Alignment.CenterStart
                    } else {
                        Alignment.CenterEnd
                    }
                ),
        )
    }
}

@Composable
private fun PlayerSeekFeedbackOverlay(
    direction: PlayerSeekDirection?,
    modifier: Modifier = Modifier,
) {
    val shown = direction ?: return
    Surface(
        modifier = modifier.padding(horizontal = 32.dp),
        shape = CircleShape,
        color = Color.Black.copy(alpha = 0.55f),
        contentColor = Color.White,
    ) {
        Text(
            text = if (shown == PlayerSeekDirection.Back) "-10s" else "+10s",
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
            style = MaterialTheme.typography.labelLarge,
        )
    }
}

internal fun playerSubtitleBottomPaddingDp(fullscreen: Boolean, controlsVisible: Boolean): Int = when {
    fullscreen && controlsVisible -> 84
    controlsVisible -> 76
    else -> 16
}

@androidx.annotation.OptIn(markerClass = [UnstableApi::class])
@Composable
private fun VideoSurface(
    player: ExoPlayer,
    onTap: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val context = LocalContext.current
    val playerView = remember {
        createComposePlayerView(context).apply {
            setShutterBackgroundColor(android.graphics.Color.TRANSPARENT)
        }
    }
    AndroidView(
        factory = { playerView },
        update = { view ->
            if (view.player !== player) view.player = player
            setPlayerViewTapHandler(view, onTap)
        },
        modifier = modifier,
    )
    DisposableEffect(player) {
        onDispose {
            if (playerView.player === player) playerView.player = null
        }
    }
}

internal fun setPlayerViewTapHandler(view: PlayerView, onTap: () -> Unit) {
    view.isClickable = true
    view.setOnClickListener { onTap() }
}

@Composable
private fun PlayerLevelFeedbackOverlay(
    feedback: PlayerLevelFeedback?,
    modifier: Modifier = Modifier,
) {
    val shown = feedback ?: return
    Surface(
        modifier = modifier.size(112.dp),
        shape = CircleShape,
        color = Color.Black.copy(alpha = 0.72f),
        contentColor = Color.White,
    ) {
        Box(contentAlignment = Alignment.Center) {
            CircularProgressIndicator(
                progress = { shown.level.coerceIn(0f, 1f) },
                color = MaterialTheme.colorScheme.primary,
                trackColor = Color.White.copy(alpha = 0.22f),
                modifier = Modifier.fillMaxSize().padding(8.dp),
            )
            Column(
                horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.spacedBy(2.dp),
            ) {
                Text(
                    text = shown.label,
                    style = MaterialTheme.typography.labelSmall,
                    color = Color.White.copy(alpha = 0.78f),
                )
                Text(
                    text = "${(shown.level * 100).toInt().coerceIn(0, 100)}%",
                    style = MaterialTheme.typography.titleMedium.copy(fontWeight = FontWeight.SemiBold),
                    color = Color.White,
                )
            }
        }
    }
}

@Composable
private fun PlayerPoster(thumbnailUri: MediaUri, modifier: Modifier = Modifier) {
    val colors = MaterialTheme.iglooColors
    Box(
        modifier = modifier.background(Color.Black),
        contentAlignment = Alignment.Center,
    ) {
        when (thumbnailUri) {
            is MediaUri.Local -> AsyncImage(
                model = thumbnailUri.file,
                contentDescription = null,
                modifier = Modifier.fillMaxSize(),
            )
            is MediaUri.Remote -> AsyncImage(
                model = rememberRemoteImageModel(thumbnailUri.url),
                contentDescription = null,
                modifier = Modifier.fillMaxSize(),
            )
            is MediaUri.Missing -> CircularProgressIndicator(color = colors.onSurfaceFaint)
        }
    }
}
