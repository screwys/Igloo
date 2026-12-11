package com.screwy.igloo.moments

enum class ShortsPlaylistType(val routeValue: String) {
    Moments("moments"),
    AllMoments("all_moments"),
    Bookmarks("bookmarks"),
    Channel("channel"),
    ChannelReposts("channel_reposts"),
    Story("story"),
    StoryTray("stories"),
}

data class ShortsPlaylistSpec(
    val type: ShortsPlaylistType,
    val playlistId: String,
) {
    val routePlaylistType: String
        get() = type.routeValue

    val routePlaylistId: String
        get() = when (type) {
            ShortsPlaylistType.Channel,
            ShortsPlaylistType.ChannelReposts,
            ShortsPlaylistType.Story -> playlistId.trim()
            ShortsPlaylistType.Bookmarks -> playlistId.trim().takeIf { it.isNotEmpty() } ?: RootPlaylistId
            ShortsPlaylistType.StoryTray -> RootPlaylistId
            else -> RootPlaylistId
        }

    val recordsMomentsCursor: Boolean
        get() = type == ShortsPlaylistType.Moments || type == ShortsPlaylistType.AllMoments

    companion object {
        const val RootPlaylistId = "_"

        fun moments(): ShortsPlaylistSpec =
            ShortsPlaylistSpec(ShortsPlaylistType.Moments, RootPlaylistId)

        fun allMoments(): ShortsPlaylistSpec =
            ShortsPlaylistSpec(ShortsPlaylistType.AllMoments, RootPlaylistId)

        fun bookmarks(playlistId: String? = RootPlaylistId): ShortsPlaylistSpec =
            ShortsPlaylistSpec(
                ShortsPlaylistType.Bookmarks,
                playlistId?.trim()?.takeIf { it.isNotEmpty() } ?: RootPlaylistId,
            )

        fun channel(channelId: String?): ShortsPlaylistSpec? {
            val id = channelId?.trim()?.takeIf { it.isNotEmpty() } ?: return null
            return ShortsPlaylistSpec(ShortsPlaylistType.Channel, id)
        }

        fun channelReposts(channelId: String?): ShortsPlaylistSpec? {
            val id = channelId?.trim()?.takeIf { it.isNotEmpty() } ?: return null
            return ShortsPlaylistSpec(ShortsPlaylistType.ChannelReposts, id)
        }

        fun story(channelId: String?): ShortsPlaylistSpec? {
            val id = channelId?.trim()?.takeIf { it.isNotEmpty() } ?: return null
            return ShortsPlaylistSpec(ShortsPlaylistType.Story, id)
        }

        fun storyTray(): ShortsPlaylistSpec =
            ShortsPlaylistSpec(ShortsPlaylistType.StoryTray, RootPlaylistId)

        fun decode(routeType: String?, routeId: String?): ShortsPlaylistSpec? {
            val type = ShortsPlaylistType.entries.firstOrNull { it.routeValue == routeType?.trim() }
                ?: return null
            return when (type) {
                ShortsPlaylistType.Moments -> moments()
                ShortsPlaylistType.AllMoments -> allMoments()
                ShortsPlaylistType.Bookmarks -> bookmarks(routeId)
                ShortsPlaylistType.Channel -> channel(routeId)
                ShortsPlaylistType.ChannelReposts -> channelReposts(routeId)
                ShortsPlaylistType.Story -> story(routeId)
                ShortsPlaylistType.StoryTray -> storyTray()
            }
        }
    }
}

internal fun shortsStartIndex(videoIds: List<String>, requestedVideoId: String?): Int {
    val target = requestedVideoId?.trim()?.takeIf { it.isNotEmpty() } ?: return 0
    return videoIds.indexOf(target).takeIf { it >= 0 } ?: 0
}

internal data class ShortsStartItem(
    val videoId: String,
    val sortAtMs: Long,
    val orderPosition: Long = 0,
)

internal data class VisibleShortsSelection(
    val videoId: String?,
    val index: Int,
)

internal fun visibleShortsSelection(
    items: List<ShortsStartItem>,
    requestedVideoId: String?,
    fallbackSortAtMs: Long? = null,
    fallbackOrderPosition: Long? = null,
): VisibleShortsSelection {
    if (items.isEmpty()) return VisibleShortsSelection(videoId = null, index = 0)
    val index = shortsStartIndex(items, requestedVideoId, fallbackSortAtMs, fallbackOrderPosition)
    return VisibleShortsSelection(videoId = items[index].videoId, index = index)
}

internal fun shortsStartIndex(
    items: List<ShortsStartItem>,
    requestedVideoId: String?,
    fallbackSortAtMs: Long? = null,
    fallbackOrderPosition: Long? = null,
): Int {
    val target = requestedVideoId?.trim()?.takeIf { it.isNotEmpty() } ?: return 0
    val exact = items.indexOfFirst { it.videoId == target }
    if (exact >= 0) return exact
    val orderPosition = fallbackOrderPosition?.takeIf { it > 0 }
    if (orderPosition != null) {
        return items.indexOfFirst { it.orderPosition >= orderPosition && it.orderPosition > 0 }
            .takeIf { it >= 0 }
            ?: items.indexOfLast { it.orderPosition > 0 }.takeIf { it >= 0 }
            ?: 0
    }
    val sortAt = fallbackSortAtMs ?: return 0
    if (items.isEmpty()) return 0
    return items.withIndex()
        .firstOrNull {
            it.value.sortAtMs > sortAt ||
                (it.value.sortAtMs == sortAt && it.value.videoId >= target)
        }
        ?.index
        ?: items.lastIndex
}
