package com.screwy.igloo.ui.nav

import androidx.compose.animation.AnimatedVisibility
import androidx.compose.animation.core.tween
import androidx.compose.animation.slideInVertically
import androidx.compose.animation.slideOutVertically
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.runtime.movableContentOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.input.nestedscroll.NestedScrollConnection
import androidx.compose.ui.input.nestedscroll.NestedScrollSource
import androidx.compose.ui.layout.onSizeChanged
import androidx.navigation.NavBackStackEntry
import kotlinx.coroutines.flow.flowOf
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.WindowInsetsSides
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.navigationBars
import androidx.compose.foundation.layout.only
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.windowInsetsPadding
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.material3.DrawerValue
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ModalNavigationDrawer
import androidx.compose.material3.SnackbarDuration
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.rememberDrawerState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.compositionLocalOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.Alignment
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalResources
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.navigation.NavController
import androidx.navigation.compose.currentBackStackEntryAsState
import com.screwy.igloo.R
import com.screwy.igloo.auth.AuthRepo
import com.screwy.igloo.auth.LogoutReason
import com.screwy.igloo.data.dao.ChannelDao
import com.screwy.igloo.data.dao.ChannelProfileDao
import com.screwy.igloo.ui.UiEffect
import com.screwy.igloo.ui.UiEffects
import com.screwy.igloo.ui.component.AppDrawer
import com.screwy.igloo.ui.component.BottomNavBar
import com.screwy.igloo.ui.component.LogoutConfirmDialog
import com.screwy.igloo.ui.component.PermanentAppSidebar
import com.screwy.igloo.ui.theme.iglooColors
import kotlinx.coroutines.launch
import org.koin.compose.koinInject

/**
 * Runtime handle for overlay-driven chrome changes inside [MainScaffold].
 * Routes keep their base chrome in [RouteChromePolicy]; transient overlays
 * acquire a state here so they cannot leave the top bar stuck hidden after
 * navigation or recomposition.
 */
class OverlayChromeController internal constructor() {
    private val hiddenTopBarCount = mutableStateOf(0)
    private val hiddenBottomNavCount = mutableStateOf(0)

    val state: OverlayChromeState
        get() = when {
            hiddenTopBarCount.value > 0 && hiddenBottomNavCount.value > 0 -> OverlayChromeState.FullscreenMedia
            hiddenTopBarCount.value > 0 -> OverlayChromeState.HideTopBar
            else -> OverlayChromeState.None
        }

    internal fun acquire(state: OverlayChromeState) {
        if (state.hidesScaffoldTopBar) hiddenTopBarCount.value = hiddenTopBarCount.value + 1
        if (state.hidesBottomNav) hiddenBottomNavCount.value = hiddenBottomNavCount.value + 1
    }

    internal fun release(state: OverlayChromeState) {
        if (state.hidesScaffoldTopBar) {
            hiddenTopBarCount.value = (hiddenTopBarCount.value - 1).coerceAtLeast(0)
        }
        if (state.hidesBottomNav) {
            hiddenBottomNavCount.value = (hiddenBottomNavCount.value - 1).coerceAtLeast(0)
        }
    }
}

val LocalOverlayChromeController = compositionLocalOf<OverlayChromeController> {
    error("OverlayChromeController not provided — wrap your composable in MainScaffold")
}

class DrawerController internal constructor(
    private val openDrawer: () -> Unit,
) {
    fun open() = openDrawer()
}

val LocalDrawerController = compositionLocalOf {
    DrawerController(openDrawer = {})
}

/**
 * Apply transient overlay chrome while [state] is active. Guarantees the state
 * is released on leave-composition so navigation away from the hosting route
 * never leaves a stuck hidden state.
 */
@Composable
fun ApplyOverlayChrome(state: OverlayChromeState) {
    val controller = LocalOverlayChromeController.current
    DisposableEffect(controller, state) {
        controller.acquire(state)
        onDispose { controller.release(state) }
    }
}

/**
 * Bottom space a screen's scrolling content should leave for the floating bottom bar.
 * The bar slides away while scrolling, so lists pad their content instead of the
 * screen shrinking around the bar.
 */
val LocalBottomBarInset = compositionLocalOf { 0.dp }

/**
 * App shell around the NavHost: drawer or wide sidebar, the floating bottom bar,
 * snackbars and global UiEffects. It stays composed across navigation so chrome
 * never rebuilds between screens; each screen draws its own top bar in [RouteFrame].
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun MainScaffold(
    navController: NavController,
    content: @Composable () -> Unit,
) {
    val uiEffects: UiEffects = koinInject()
    val authRepo: AuthRepo = koinInject()
    val resources = LocalResources.current
    val density = LocalDensity.current
    val drawerState = rememberDrawerState(DrawerValue.Closed)
    val snackbarHostState = remember { SnackbarHostState() }
    val coroutineScope = rememberCoroutineScope()
    val overlayChromeController = remember { OverlayChromeController() }
    var showLogoutConfirmation by remember { mutableStateOf(false) }
    val backStackEntry by navController.currentBackStackEntryAsState()
    val currentRoute = backStackEntry?.destination?.route
    val chromePolicy = routeChromePolicyFor(currentRoute)
    val adaptiveLayout = rememberIglooAdaptiveLayout()
    val compactDrawerEnabled = !adaptiveLayout.isWide && chromePolicy.drawerChrome == DrawerChrome.Enabled
    val wideSidebarEnabled = adaptiveLayout.isWide && chromePolicy.wideDrawerChrome == DrawerChrome.Enabled
    val fullscreenOverlayActive = overlayChromeController.state == OverlayChromeState.FullscreenMedia
    val showPermanentSidebar = wideSidebarEnabled && !fullscreenOverlayActive
    val currentCompactDrawerEnabled by rememberUpdatedState(compactDrawerEnabled)
    val drawerController = remember {
        DrawerController {
            if (currentCompactDrawerEnabled) coroutineScope.launch { drawerState.open() }
        }
    }

    val showBottomBar = !adaptiveLayout.isWide &&
        chromePolicy.showsBottomNav &&
        !overlayChromeController.state.hidesBottomNav
    var bottomBarScrolledAway by remember { mutableStateOf(false) }
    var bottomBarHeightPx by remember { mutableIntStateOf(0) }
    LaunchedEffect(currentRoute) { bottomBarScrolledAway = false }
    val hidesOnScroll = chromePolicy.bottomChrome == BottomChrome.Visible
    val bottomBarScrollConnection = remember {
        object : NestedScrollConnection {
            override fun onPostScroll(consumed: Offset, available: Offset, source: NestedScrollSource): Offset {
                if (consumed.y < -BottomBarScrollThresholdPx) bottomBarScrolledAway = true
                else if (consumed.y > BottomBarScrollThresholdPx) bottomBarScrolledAway = false
                return Offset.Zero
            }
        }
    }
    val bottomBarVisible = showBottomBar && !(hidesOnScroll && bottomBarScrolledAway)
    val bottomBarInset = if (showBottomBar) with(density) { bottomBarHeightPx.toDp() } else 0.dp

    LaunchedEffect(resources) {
        uiEffects.flow.collect { effect ->
            when (effect) {
                is UiEffect.Toast -> {
                    snackbarHostState.showSnackbar(
                        message = effect.message,
                        duration = if (effect.longDuration) SnackbarDuration.Long else SnackbarDuration.Short,
                    )
                }
                is UiEffect.ToastRes -> {
                    val message = if (effect.formatArgs.isEmpty()) {
                        resources.getString(effect.resId)
                    } else {
                        resources.getString(effect.resId, *effect.formatArgs.toTypedArray())
                    }
                    snackbarHostState.showSnackbar(
                        message = message,
                        duration = if (effect.longDuration) SnackbarDuration.Long else SnackbarDuration.Short,
                    )
                }
                is UiEffect.DialogError -> {
                    snackbarHostState.showSnackbar(
                        message = "${effect.title}: ${effect.body}",
                        duration = SnackbarDuration.Long,
                    )
                }
                is UiEffect.NavigateTo,
                UiEffect.RequireLogin -> Unit
            }
        }
    }

    // One stable slot for the NavHost so switching between drawer and sidebar layouts
    // moves the screens instead of recreating them.
    val shellContent = remember {
        movableContentOf { innerContent: @Composable () -> Unit ->
            innerContent()
        }
    }
    val body: @Composable () -> Unit = {
        Box(
            modifier = Modifier
                .fillMaxSize()
                .background(MaterialTheme.colorScheme.background)
                .nestedScroll(bottomBarScrollConnection),
        ) {
            CompositionLocalProvider(
                LocalOverlayChromeController provides overlayChromeController,
                LocalDrawerController provides drawerController,
                LocalBottomBarInset provides bottomBarInset,
            ) {
                content()
            }
            AnimatedVisibility(
                visible = bottomBarVisible,
                enter = slideInVertically(tween(BottomBarAnimationMs)) { it },
                exit = slideOutVertically(tween(BottomBarAnimationMs)) { it },
                modifier = Modifier
                    .align(Alignment.BottomCenter)
                    .onSizeChanged { bottomBarHeightPx = it.height },
            ) {
                BottomNavBar(navController = navController)
            }
            SnackbarHost(
                hostState = snackbarHostState,
                modifier = Modifier
                    .align(Alignment.BottomCenter)
                    .padding(bottom = if (bottomBarVisible) bottomBarInset else 0.dp)
                    .windowInsetsPadding(WindowInsets.navigationBars.only(WindowInsetsSides.Bottom)),
            )
        }
    }

    when {
        showPermanentSidebar -> Row(
            modifier = Modifier
                .fillMaxSize()
                .windowInsetsPadding(WindowInsets.navigationBars.only(WindowInsetsSides.Bottom)),
        ) {
            PermanentAppSidebar(
                navController = navController,
                width = adaptiveLayout.sidebarWidthDp.dp,
                onLogoutClick = { showLogoutConfirmation = true },
            )
            Box(
                modifier = Modifier
                    .weight(1f)
                    .fillMaxHeight(),
            ) {
                shellContent(body)
            }
        }
        adaptiveLayout.isWide -> shellContent(body)
        else -> ModalNavigationDrawer(
            drawerState = drawerState,
            // The drawer opens from the top bar's menu button (and the Moments edge handle);
            // content drags only close it once open.
            gesturesEnabled = drawerState.isOpen,
            drawerContent = {
                AppDrawer(
                    navController = navController,
                    drawerState = drawerState,
                    onCloseDrawer = { coroutineScope.launch { drawerState.close() } },
                    onLogoutClick = {
                        coroutineScope.launch {
                            drawerState.close()
                            showLogoutConfirmation = true
                        }
                    },
                )
            },
        ) {
            shellContent(body)
        }
    }

    if (showLogoutConfirmation) {
        LogoutConfirmDialog(
            onConfirm = {
                showLogoutConfirmation = false
                coroutineScope.launch {
                    authRepo.logout(LogoutReason.UserInitiated)
                    navController.navigate(RouteRegistry.Login.route) {
                        popUpTo(navController.graph.id) { inclusive = true }
                    }
                }
            },
            onDismiss = { showLogoutConfirmation = false },
        )
    }
}

/**
 * Per-screen frame: the screen's own pinned top bar and its content area. It reads
 * chrome from its own back stack entry, so a screen leaving during a transition keeps
 * its title and buttons.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun RouteFrame(
    entry: NavBackStackEntry,
    navController: NavController,
    content: @Composable () -> Unit,
) {
    val channelDao: ChannelDao = koinInject()
    val channelProfileDao: ChannelProfileDao = koinInject()
    val route = entry.destination.route
    val chromePolicy = routeChromePolicyFor(route)
    val adaptiveLayout = rememberIglooAdaptiveLayout()
    val overlayChromeController = LocalOverlayChromeController.current
    val drawerController = LocalDrawerController.current
    val compactDrawerEnabled = !adaptiveLayout.isWide && chromePolicy.drawerChrome == DrawerChrome.Enabled
    val fullscreenOverlayActive = overlayChromeController.state == OverlayChromeState.FullscreenMedia
    val showTopBar = chromePolicy.usesScaffoldTopBar && !overlayChromeController.state.hidesScaffoldTopBar
    val showTopBarBackButton = shouldShowScaffoldBackButton(
        route = route,
        wideLayout = adaptiveLayout.isWide,
        compactDrawerEnabled = compactDrawerEnabled,
    )
    val channelId = entry.arguments?.getString("channel_id")?.takeIf { it.isNotBlank() }
    val channel by remember(channelId) {
        channelId?.let(channelDao::getByIdFlow) ?: flowOf(null)
    }.collectAsStateWithLifecycle(initialValue = null)
    val channelProfile by remember(channelId) {
        channelId?.let(channelProfileDao::getByIdFlow) ?: flowOf(null)
    }.collectAsStateWithLifecycle(initialValue = null)
    val topBarTitle = when (val title = chromePolicy.topBarTitle) {
        is TopBarTitle.Static -> title.value
        is TopBarTitle.Resource -> stringResource(title.id)
        TopBarTitle.Channel -> channelProfile?.displayName
            ?.takeIf { it.isNotBlank() }
            ?: channel?.name?.takeIf { it.isNotBlank() }
            ?: channelProfile?.handle?.takeIf { it.isNotBlank() }
            ?: stringResource(R.string.label_channel)
        TopBarTitle.None -> null
    }
    // Moments keeps the bar fixed under its player; other screens scroll under the floating bar.
    val pinnedBottomInset = if (chromePolicy.bottomChrome == BottomChrome.Pinned) LocalBottomBarInset.current else 0.dp

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MaterialTheme.colorScheme.background),
    ) {
        if (showTopBar) {
            TopAppBar(
                title = {
                    if (!topBarTitle.isNullOrBlank()) {
                        Text(text = topBarTitle, maxLines = 1)
                    }
                },
                navigationIcon = {
                    if (compactDrawerEnabled) {
                        IconButton(onClick = drawerController::open) {
                            Icon(Icons.Default.Menu, stringResource(R.string.action_open_drawer))
                        }
                    } else if (showTopBarBackButton) {
                        IconButton(onClick = { navController.popBackStack() }) {
                            Icon(Icons.AutoMirrored.Filled.ArrowBack, stringResource(R.string.action_back))
                        }
                    }
                },
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = MaterialTheme.iglooColors.surface,
                    titleContentColor = MaterialTheme.iglooColors.onSurface,
                    navigationIconContentColor = MaterialTheme.iglooColors.onSurface,
                ),
            )
        }
        AdaptiveContentHost(
            route = route,
            layout = adaptiveLayout,
            forceFullBleed = fullscreenOverlayActive,
            modifier = Modifier
                .weight(1f)
                .fillMaxWidth()
                .padding(bottom = pinnedBottomInset),
        ) {
            content()
        }
    }
}

private const val BottomBarAnimationMs = 200
private const val BottomBarScrollThresholdPx = 4f

@Composable
private fun AdaptiveContentHost(
    route: String?,
    layout: IglooAdaptiveLayout,
    forceFullBleed: Boolean,
    modifier: Modifier = Modifier,
    content: @Composable () -> Unit,
) {
    val kind = wideContentKindForRoute(route)
    if ((!layout.isWide && kind != WideContentKind.MomentsStage) || forceFullBleed) {
        Box(modifier = modifier.fillMaxSize()) {
            content()
        }
        return
    }

    BoxWithConstraints(
        modifier = modifier.fillMaxSize(),
        contentAlignment = Alignment.TopCenter,
    ) {
        if (kind == WideContentKind.MomentsStage) {
            val availableWidthDp = maxWidth.value.toInt()
            val availableHeightDp = maxHeight.value.toInt()
            val stage = if (layout.isWide) {
                wideMomentsStageSizeDp(
                    availableWidthDp = availableWidthDp,
                    availableHeightDp = availableHeightDp,
                )
            } else {
                compactMomentsStageSizeDp(
                    availableWidthDp = availableWidthDp,
                    availableHeightDp = availableHeightDp,
                )
            }
            Box(
                modifier = Modifier
                    .align(Alignment.Center)
                    .width(stage.widthDp.dp)
                    .height(stage.heightDp.dp),
            ) {
                content()
            }
        } else {
            val contentWidth = minOf(maxWidth, wideContentMaxWidthDp(kind).dp)
            Box(
                modifier = Modifier
                    .width(contentWidth)
                    .fillMaxHeight(),
            ) {
                content()
            }
        }
    }
}

private fun shouldShowScaffoldBackButton(
    route: String?,
    wideLayout: Boolean,
    compactDrawerEnabled: Boolean,
): Boolean {
    if (!wideLayout) return !compactDrawerEnabled
    return route !in setOf(
        RouteRegistry.Feed.route,
        RouteRegistry.Videos.route,
        RouteRegistry.Moments.route,
        RouteRegistry.Bookmarks.route,
        RouteRegistry.Liked.route,
        RouteRegistry.Downloaded.route,
    )
}
