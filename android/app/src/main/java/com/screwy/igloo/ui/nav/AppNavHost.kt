package com.screwy.igloo.ui.nav

import android.content.Intent
import androidx.activity.ComponentActivity
import androidx.activity.compose.LocalActivity
import androidx.compose.animation.AnimatedContentTransitionScope
import androidx.compose.animation.EnterTransition
import androidx.compose.animation.ExitTransition
import androidx.compose.animation.core.FastOutLinearInEasing
import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.LinearOutSlowInEasing
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.scaleIn
import androidx.compose.animation.slideInHorizontally
import androidx.compose.animation.slideOutHorizontally
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.navigation.NavBackStackEntry
import androidx.navigation.NavController
import androidx.navigation.NavGraphBuilder
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.currentBackStackEntryAsState
import androidx.navigation.compose.rememberNavController
import androidx.navigation.navDeepLink
import androidx.core.util.Consumer
import com.screwy.igloo.auth.AuthRepo
import com.screwy.igloo.auth.LoginRoute
import com.screwy.igloo.bookmarks.BookmarksRoute
import com.screwy.igloo.channel.ChannelRoute
import com.screwy.igloo.data.PreferencesRepo
import com.screwy.igloo.feed.FeedRoute
import com.screwy.igloo.videos.BroadcastsViewModel
import com.screwy.igloo.liked.LikedRoute
import com.screwy.igloo.logs.LogFilter
import com.screwy.igloo.logs.LogsRoute
import com.screwy.igloo.media.MediaRoute
import com.screwy.igloo.moments.MomentsRoute
import com.screwy.igloo.moments.ShortsRoute
import com.screwy.igloo.moments.TikTokLiveRoute
import com.screwy.igloo.player.PlayerRoute
import com.screwy.igloo.settings.AccountRoute
import com.screwy.igloo.settings.FeedRoute as FeedSettingsRoute
import com.screwy.igloo.settings.PlaybackRoute
import com.screwy.igloo.settings.SettingsHubRoute
import com.screwy.igloo.settings.SponsorBlockRoute
import com.screwy.igloo.settings.StorageRoute
import com.screwy.igloo.settings.ThemeRoute
import com.screwy.igloo.thread.ThreadRoute
import com.screwy.igloo.ui.UiEffect
import com.screwy.igloo.ui.UiEffects
import com.screwy.igloo.videos.DownloadedRoute
import com.screwy.igloo.videos.VideosRoute
import org.koin.compose.koinInject
import org.koin.androidx.compose.koinViewModel

/**
 * Root NavHost.
 *
 * Deep links: `igloo://channel/{id}`, `igloo://youtube/{id}`, `igloo://tt/{id}`,
 * `igloo://ig/{id}`, `igloo://tw/{id}`.
 */
@Composable
fun AppNavHost() {
    val navController = rememberNavController()
    val activity = LocalActivity.current as? ComponentActivity
    DisposableEffect(activity, navController) {
        val listener = Consumer<Intent> { intent ->
            val current = navController.currentBackStackEntry
            val currentVideo = current?.arguments?.getString("video_id")
            if (current?.destination?.route != RouteRegistry.Player.route ||
                intent.dataString != "igloo://youtube/$currentVideo"
            ) {
                navController.handleDeepLink(intent)
            }
        }
        activity?.addOnNewIntentListener(listener)
        onDispose { activity?.removeOnNewIntentListener(listener) }
    }
    val adaptiveLayout = rememberIglooAdaptiveLayout()
    val backStackEntry by navController.currentBackStackEntryAsState()
    val authRepo: AuthRepo = koinInject()
    val uiEffects: UiEffects = koinInject()
    val startDestination = if (!authRepo.hasSessionSync()) {
        RouteRegistry.Login.route
    } else {
        val prefs: PreferencesRepo = koinInject()
        val pref = prefs.startingPageSync()
        if (pref in PreferencesRepo.Defaults.VALID_STARTING_PAGES) pref else RouteRegistry.Feed.route
    }

    LaunchedEffect(navController, uiEffects) {
        uiEffects.flow.collect { effect ->
            when (effect) {
                is UiEffect.NavigateTo -> navController.navigate(effect.route)
                UiEffect.RequireLogin -> {
                    navController.navigate(RouteRegistry.Login.route) {
                        popUpTo(navController.graph.id) { inclusive = true }
                    }
                }
                is UiEffect.Toast,
                is UiEffect.ToastRes,
                is UiEffect.DialogError -> Unit
            }
        }
    }

    ApplyRouteOrientation(
        route = backStackEntry?.destination?.route,
        layout = adaptiveLayout,
    )

    MainScaffold(navController = navController) {
        NavHost(
            navController = navController,
            startDestination = startDestination,
            enterTransition = { routeEnterTransition(forward = true) },
            exitTransition = { routeExitTransition(forward = true) },
            popEnterTransition = { routeEnterTransition(forward = false) },
            popExitTransition = { routeExitTransition(forward = false) },
        ) {
            directDestination(RouteRegistry.Login) { LoginRoute(navController) }

            scaffoldDestination(navController, RouteRegistry.Feed) { FeedRoute(navController) }
            directDestination(RouteRegistry.Videos) {
                val broadcastsVm: BroadcastsViewModel = koinViewModel(viewModelStoreOwner = navController.getBackStackEntry(navController.graph.id))
                VideosRoute(navController, broadcastsVm, entry = it)
            }

            scaffoldDestination(navController, RouteRegistry.Moments) { MomentsRoute(navController) }

            scaffoldDestination(navController, RouteRegistry.Bookmarks) {
                BookmarksRoute(navController = navController)
            }
            scaffoldDestination(navController, RouteRegistry.Liked) { LikedRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.Downloaded) { DownloadedRoute(navController) }

            scaffoldDestination(navController, RouteRegistry.Channel) { entry ->
                val channelId = entry.arguments!!.getString("channel_id")!!
                val initialSnapshot = remember(entry) {
                    navController.consumeProfileOpenSnapshotFromPrevious()
                }
                ChannelRoute(
                    channelId = channelId,
                    navController = navController,
                    initialSnapshot = initialSnapshot,
                )
            }

            scaffoldDestination(navController, RouteRegistry.Shorts) { entry ->
                val explicitInitialSelection = remember(entry) {
                    navController.consumeShortsInitialSelectionExplicitFromPrevious()
                }
                ShortsRoute(
                    playlistType = entry.arguments!!.getString("playlist_type")!!,
                    playlistId = entry.arguments!!.getString("playlist_id")!!,
                    videoId = entry.arguments!!.getString("video_id")!!,
                    initialSelectionExplicit = explicitInitialSelection,
                    navController = navController,
                )
            }

            scaffoldDestination(navController, RouteRegistry.TikTokLive) { entry ->
                TikTokLiveRoute(entry.arguments!!.getString("channel_id")!!, navController)
            }

            directDestination(RouteRegistry.Media) { entry ->
                MediaRoute(
                    ownerKind = entry.arguments!!.getString("owner_kind")!!,
                    ownerId = entry.arguments!!.getString("owner_id")!!,
                    index = entry.arguments!!.getString("index")!!.toIntOrNull() ?: 0,
                    navController = navController,
                )
            }

            directDestination(RouteRegistry.Player) { entry ->
                val videoId = entry.arguments!!.getString("video_id")!!
                PlayerRoute(videoId = videoId, navController = navController)
            }

            scaffoldDestination(navController, RouteRegistry.Thread) { entry ->
                val tweetId = entry.arguments!!.getString("tweet_id")!!
                ThreadRoute(tweetId = tweetId, navController = navController)
            }

            scaffoldDestination(navController, RouteRegistry.Settings) { SettingsHubRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.ThemeSettings) { ThemeRoute() }
            scaffoldDestination(navController, RouteRegistry.PlaybackSettings) { PlaybackRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.FeedSettings) { FeedSettingsRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.SponsorBlockSettings) { SponsorBlockRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.StorageSettings) { StorageRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.AccountSettings) { AccountRoute(navController) }
            scaffoldDestination(navController, RouteRegistry.Logs) { LogsRoute(navController = navController) }
            scaffoldDestination(navController, RouteRegistry.OutboxLogs) {
                LogsRoute(navController = navController, initialFilter = LogFilter.Outbox)
            }
        }
    }
}

private fun NavGraphBuilder.scaffoldDestination(
    navController: NavController,
    spec: IglooRouteSpec,
    content: @Composable (NavBackStackEntry) -> Unit,
) {
    composable(
        route = spec.route,
        deepLinks = spec.deepLinks.toNavDeepLinks(),
    ) { entry ->
        RouteFrame(entry = entry, navController = navController) {
            content(entry)
        }
    }
}

private fun NavGraphBuilder.directDestination(
    spec: IglooRouteSpec,
    content: @Composable (NavBackStackEntry) -> Unit,
) {
    composable(
        route = spec.route,
        deepLinks = spec.deepLinks.toNavDeepLinks(),
    ) { entry ->
        content(entry)
    }
}

private val TopLevelRoutes = setOf(
    RouteRegistry.Feed.route,
    RouteRegistry.Videos.route,
    RouteRegistry.Moments.route,
    RouteRegistry.Bookmarks.route,
    RouteRegistry.Liked.route,
    RouteRegistry.Downloaded.route,
    RouteRegistry.Settings.route,
)

private val FullscreenRoutes = setOf(
    RouteRegistry.Media.route,
    RouteRegistry.Player.route,
)

private const val RouteFadeOutMs = 90
private const val RouteFadeInMs = 210
private const val RouteSlideMs = 300

private fun AnimatedContentTransitionScope<NavBackStackEntry>.isTabSwitch(): Boolean =
    initialState.destination.route in TopLevelRoutes && targetState.destination.route in TopLevelRoutes

private fun AnimatedContentTransitionScope<NavBackStackEntry>.involvesFullscreen(): Boolean =
    initialState.destination.route in FullscreenRoutes || targetState.destination.route in FullscreenRoutes

// Fade-through between top-level screens; a short shared-axis slide for screens opened on top.
private fun AnimatedContentTransitionScope<NavBackStackEntry>.routeEnterTransition(forward: Boolean): EnterTransition {
    val fade = fadeIn(tween(RouteFadeInMs, delayMillis = RouteFadeOutMs, easing = LinearOutSlowInEasing))
    return when {
        isTabSwitch() -> fade
        involvesFullscreen() -> fade + scaleIn(tween(RouteSlideMs, easing = FastOutSlowInEasing), initialScale = 0.96f)
        else -> fade + slideInHorizontally(tween(RouteSlideMs, easing = FastOutSlowInEasing)) { width ->
            if (forward) width / 10 else -width / 10
        }
    }
}

private fun AnimatedContentTransitionScope<NavBackStackEntry>.routeExitTransition(forward: Boolean): ExitTransition {
    val fade = fadeOut(tween(RouteFadeOutMs, easing = FastOutLinearInEasing))
    return when {
        isTabSwitch() -> fade
        involvesFullscreen() -> fade
        else -> fade + slideOutHorizontally(tween(RouteSlideMs, easing = FastOutSlowInEasing)) { width ->
            if (forward) -width / 10 else width / 10
        }
    }
}

private fun List<String>.toNavDeepLinks() = map { pattern ->
    navDeepLink { uriPattern = pattern }
}
