// SPDX-License-Identifier: AGPL-3.0-only
// RecyclerView list/header/video behavior is adapted from Flare's AGPL-3.0 timeline patterns.

package com.screwy.igloo.ui.component

import android.annotation.SuppressLint
import android.content.Context
import android.content.res.ColorStateList
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.text.TextUtils
import android.text.method.LinkMovementMethod
import android.view.Gravity
import android.view.MotionEvent
import android.view.View
import android.view.ViewGroup
import android.widget.FrameLayout
import android.widget.HorizontalScrollView
import android.widget.ImageButton
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.ui.unit.dp
import androidx.core.view.doOnLayout
import androidx.media3.common.util.UnstableApi
import androidx.media3.ui.AspectRatioFrameLayout
import androidx.recyclerview.widget.RecyclerView
import coil3.ImageLoader
import coil3.request.Disposable
import coil3.request.error
import coil3.request.placeholder
import coil3.target.ImageViewTarget
import com.screwy.igloo.R
import com.screwy.igloo.data.entity.FeedRow
import com.screwy.igloo.data.entity.ThreadedFeedRow
import com.screwy.igloo.feed.FeedMediaCellModel
import com.screwy.igloo.feed.FeedMediaGridModel
import com.screwy.igloo.feed.FeedTaggedAccount
import com.screwy.igloo.feed.SocialPostModel
import com.screwy.igloo.feed.buildSocialPostModel
import com.screwy.igloo.feed.feedMediaViewerIndex
import com.screwy.igloo.media.MediaResolvers
import com.screwy.igloo.media.MediaUri
import com.screwy.igloo.net.IglooHostProvider
import com.screwy.igloo.net.auth.AuthTokenProvider
import kotlin.math.abs
import kotlin.math.sign
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.collect
import kotlinx.coroutines.launch
import java.text.DateFormat
import java.text.NumberFormat
import java.util.Date

internal class NativeFeedViewHolder(
    context: Context,
    private val imageLoader: ImageLoader,
    private val authTokens: AuthTokenProvider,
    private val iglooHostProvider: IglooHostProvider,
    private val mediaResolvers: MediaResolvers,
    private val scope: CoroutineScope,
    private val getColors: () -> NativeFeedColors,
    private val getCallbacks: () -> NativeFeedCallbacks,
    private val inlineVideoManager: NativeInlineVideoManager,
) : RecyclerView.ViewHolder(NativeFeedCardViews(context).root) {
    private val views: NativeFeedCardViews = itemView.tag as NativeFeedCardViews
    private val videoSlots = mutableListOf<NativeVideoSlot>()
    private val avatarJobs = mutableMapOf<ImageView, Job>()
    private val avatarRequests = mutableMapOf<ImageView, Disposable>()
    private var boundRow: NativeFeedAdapterItem.Post? = null
    private var showTranslatedBody = true
    private var showTranslatedQuote = true
    private var bodyExpanded = false

    fun bind(adapterRow: NativeFeedAdapterItem.Post) {
        val previousId = boundRow?.id
        if (previousId != adapterRow.id) {
            showTranslatedBody = true
            showTranslatedQuote = true
            bodyExpanded = false
        }
        boundRow = adapterRow
        videoSlots.forEach { inlineVideoManager.detachSlot(it.key) }
        videoSlots.clear()

        val colors = getColors()
        val callbacks = getCallbacks()
        val post = adapterRow.post
        val row = adapterRow.threaded.row
        val item = row.item
        val shareUrl = feedShareUrl(row).trim()
        val bodyTranslation = item.bodyTranslation?.takeIf { it.isNotBlank() }
        val quoteTranslation = item.quoteTranslation?.takeIf { it.isNotBlank() }
        val bodyText =
            if (showTranslatedBody && bodyTranslation != null) {
                    bodyTranslation
                } else {
                    item.bodyText.orEmpty()
                }
                .let { stripReplyPrefix(row, it) }
        val translationPill =
            nativeTranslationPillForText(
                lang = item.lang,
                sourceLang = item.bodySourceLang,
                text = item.bodyText,
                active = showTranslatedBody && bodyTranslation != null,
                enabled = bodyTranslation != null,
            )

        views.applyColors(colors)
        views.root.setOnClickListener { callbacks.onRowClick(row) }
        views.root.setOnLongClickListener {
            showMenu(views.actionContainer, row)
            true
        }

        bindThread(adapterRow.threaded, adapterRow.chainPosts, colors, callbacks)
        bindRetweeter(row, callbacks, colors)
        bindHeader(
            header = views.header,
            channelId = item.channelId.orEmpty(),
            displayName = post.author.displayName,
            handle = post.author.handle,
            accountRegion = row.authorAccountRegion,
            accountDetailsJson = row.authorAccountDetailsJson,
            timestamp = localizedRelativeTime(views.root.context, item.publishedAt),
            showFollow = item.channelId?.isNotBlank() == true,
            isFollowed = row.channelIsFollowed == 1,
            colors = colors,
            translation = translationPill,
            onClick = {
                if (post.author.channelId.isNotBlank()) {
                    callbacks.onProfileOpen(post)
                } else if (post.author.handle.isNotBlank()) {
                    callbacks.onMentionClick(post.author.handle)
                }
            },
            onFollowClick = {
                val channelId = item.channelId?.takeIf { it.isNotBlank() } ?: return@bindHeader
                if (row.channelIsFollowed == 1) {
                    callbacks.onRequestUnfollowConfirmation(channelId)
                } else {
                    callbacks.onFollowToggle(channelId, true)
                }
            },
            onTranslationClick = {
                if (bodyTranslation != null) {
                    showTranslatedBody = !showTranslatedBody
                    bind(adapterRow)
                }
            },
        )

        bindReply(row, callbacks, colors, visible = adapterRow.threaded.chain.isEmpty())
        views.articleTitle.text = item.articleTitle.orEmpty()
        views.articleTitle.setTextColor(colors.onSurface)
        views.articleTitle.visibility = if (item.articleTitle.isNullOrBlank()) View.GONE else View.VISIBLE
        bindBody(
            textView = views.body,
            moreView = views.showMore,
            text = bodyText,
            colors = colors,
            callbacks = callbacks,
            articleTitle = item.articleTitle,
            showFullArticle = adapterRow.showFullArticles,
            onArticleOpen = { callbacks.onRowClick(row) },
        )
        bindMediaGrid(
            container = views.media,
            ownerKeyPrefix = item.tweetId,
            row = row,
            grid = post.media.grid,
            mediaIndexOffset = 0,
            colors = colors,
            callbacks = callbacks,
        )
        bindDetails(views.details, item.pollJson, item.communityNote, colors, callbacks)
        bindQuote(row, post, quoteTranslation, colors, callbacks)
        bindActions(row, post, shareUrl, colors, callbacks)
        bindThreadCapsule(adapterRow.threaded, colors, callbacks)
    }

    fun bindLikeBookmarkState(adapterRow: NativeFeedAdapterItem.Post) {
        if (boundRow?.id != adapterRow.id) {
            bind(adapterRow)
            return
        }
        boundRow = adapterRow
        val colors = getColors()
        val callbacks = getCallbacks()
        bindThreadActionState(adapterRow, colors, callbacks)
        val row = adapterRow.threaded.row
        bindActions(
            row = row,
            post = adapterRow.post,
            shareUrl = feedShareUrl(row).trim(),
            colors = colors,
            callbacks = callbacks,
        )
    }

    fun bindMediaState(adapterRow: NativeFeedAdapterItem.Post) {
        if (boundRow?.id != adapterRow.id) {
            bind(adapterRow)
            return
        }
        boundRow = adapterRow
        videoSlots.forEach { inlineVideoManager.detachSlot(it.key) }
        videoSlots.clear()

        val colors = getColors()
        val callbacks = getCallbacks()
        val row = adapterRow.threaded.row
        val post = adapterRow.post
        bindMediaGrid(
            container = views.media,
            ownerKeyPrefix = row.item.tweetId,
            row = row,
            grid = post.media.grid,
            mediaIndexOffset = 0,
            colors = colors,
            callbacks = callbacks,
        )
        bindQuoteMedia(row, post, colors, callbacks)
    }

    fun recycle() {
        videoSlots.forEach { inlineVideoManager.detachSlot(it.key) }
        videoSlots.clear()
        cancelAvatarJobs()
        views.media.removeAllViews()
        views.quoteMedia.removeAllViews()
        boundRow = null
    }

    fun videoSlotsForSelection(): List<NativeVideoSlot> = videoSlots

    private fun bindThread(
        threaded: ThreadedFeedRow,
        chainPosts: List<SocialPostModel>,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        cancelAvatarJobsUnder(views.thread)
        views.thread.removeAllViews()
        val chain = threaded.chain
        if (chain.isEmpty()) {
            views.thread.visibility = View.GONE
            return
        }

        views.thread.visibility = View.VISIBLE
        val visibleChain = nativeThreadPreviewAncestors(chain)
        val chainPostsById = chainPosts.associateBy { it.row.item.tweetId }
        visibleChain.forEachIndexed { index, row ->
            val params = verticalSpacingLayoutParams().apply { if (index == 0) topMargin = 0 }
            val post = chainPostsById[row.item.tweetId] ?: buildSocialPostModel(row, emptyMap())
            views.thread.addView(
                threadAncestorView(
                    post = post,
                    ownerKeyPrefix = "thread:${threaded.row.item.tweetId}:${row.item.tweetId}",
                    colors = colors,
                    callbacks = callbacks,
                ),
                params,
            )
        }
    }

    private fun bindThreadActionState(
        adapterRow: NativeFeedAdapterItem.Post,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        nativeThreadActionPosts(adapterRow).forEach { post ->
            val actions =
                views.thread.findViewWithTag<LinearLayout>(
                    nativeThreadActionsTag(post.row.item.tweetId)
                ) ?: return@forEach
            bindActionRow(
                container = actions,
                row = post.row,
                post = post,
                shareUrl = feedShareUrl(post.row).trim(),
                colors = colors,
                callbacks = callbacks,
            )
        }
    }

    private fun bindThreadCapsule(
        threaded: ThreadedFeedRow,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        val chain = threaded.chain
        if (!nativeThreadCapsuleVisible(chain)) {
            views.threadCapsule.visibility = View.GONE
            views.threadCapsule.setOnClickListener(null)
            views.threadCapsuleText.text = ""
            cancelAvatarJobsUnder(views.threadCapsuleAvatars)
            views.threadCapsuleAvatars.removeAllViews()
            return
        }
        val context = views.root.context
        val postCount = threadCapsulePostCount(threaded)
        val peopleCount = threadCapsulePeopleCount(threaded)
        views.threadCapsule.visibility = View.VISIBLE
        views.threadCapsuleText.text =
            context.getString(R.string.feed_thread_capsule, postCount, peopleCount) +
                " - " +
                context.getString(R.string.feed_thread_open_inline)
        views.threadCapsule.contentDescription =
            context.getString(R.string.feed_thread_open_capsule_a11y, postCount, peopleCount)
        views.threadCapsuleText.setTextColor(colors.onSurfaceMuted)
        views.threadCapsule.background =
            roundedStroke(Color.TRANSPARENT, colors.borderSubtle, dp(1), dp(14))
        views.threadCapsule.setOnClickListener { callbacks.onQuoteOpen(threaded.row) }
        bindThreadCapsuleAvatars(threaded, colors)
    }

    private fun threadAncestorView(
        post: SocialPostModel,
        ownerKeyPrefix: String,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ): LinearLayout {
        val row = post.row
        val item = row.item
        val authorHandle = normalizeHandle(row.authorHandle)
        val authorDisplay =
            displayLabel(
                primary = row.authorDisplayName,
                fallback = row.channelName,
                handle = authorHandle,
            )
        val container =
            LinearLayout(views.root.context).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(0, dp(5), 0, dp(5))
                setOnClickListener { callbacks.onRowClick(row) }
            }
        val header = NativeIdentityHeaderViews(views.root.context)
        bindHeader(
            header = header,
            channelId = item.channelId.orEmpty(),
            displayName = authorDisplay,
            handle = authorHandle,
            accountRegion = row.authorAccountRegion,
            accountDetailsJson = row.authorAccountDetailsJson,
            timestamp = localizedRelativeTime(views.root.context, item.publishedAt),
            showFollow = false,
            isFollowed = false,
            colors = colors,
            translation = null,
            onClick = {
                if (authorHandle.isNotBlank()) {
                    callbacks.onMentionClick(authorHandle)
                }
            },
            onFollowClick = {},
        )
        container.addView(header.root)

        val body = if (!item.articleTitle.isNullOrBlank()) {
            item.articleTitle + "\n" + item.bodyText.orEmpty().take(600)
        } else stripReplyPrefix(row, item.bodyText.orEmpty())
        if (body.isNotBlank()) {
            container.addView(
                bodyText(views.root.context).apply {
                    setTextColor(colors.onSurface)
                    bindMentionText(this, body, colors, callbacks)
                    maxLines = NativeFeedParentBodyCollapsedLines
                    ellipsize = TextUtils.TruncateAt.END
                }
            )
        }
        if (post.media.grid.mediaCount > 0) {
            val media =
                LinearLayout(views.root.context).apply { orientation = LinearLayout.VERTICAL }
            bindMediaGrid(
                container = media,
                ownerKeyPrefix = ownerKeyPrefix,
                row = row,
                grid = post.media.grid,
                mediaIndexOffset = 0,
                colors = colors,
                callbacks = callbacks,
            )
            container.addView(
                media,
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT,
            )
        }
        if (!item.pollJson.isNullOrBlank() || !item.communityNote.isNullOrBlank()) {
            val details = LinearLayout(views.root.context).apply { orientation = LinearLayout.VERTICAL }
            bindDetails(details, item.pollJson, item.communityNote, colors, callbacks)
            container.addView(details)
        }
        container.addView(
            threadAncestorActions(post, colors, callbacks),
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(40)),
        )
        return container
    }

    private fun bindRetweeter(
        row: FeedRow,
        callbacks: NativeFeedCallbacks,
        colors: NativeFeedColors,
    ) {
        val item = row.item
        if (!shouldShowRepostAttribution(row)) {
            views.retweeter.visibility = View.GONE
            views.retweeter.setCompoundDrawablesWithIntrinsicBounds(null, null, null, null)
            return
        }
        val context = views.root.context
        val handle = row.reposterHandle ?: row.sourceHandle ?: ""
        val label =
            row.reposterDisplayName?.takeIf { it.isNotBlank() }
                ?: normalizeHandle(handle).takeIf { it.isNotBlank() }
        val icon =
            context.getDrawable(R.drawable.ic_feed_repost_24)?.mutate()?.apply {
                setTint(colors.onSurfaceMuted)
                setBounds(0, 0, dp(16), dp(16))
            }
        views.retweeter.visibility = View.VISIBLE
        views.retweeter.text =
            if (label.isNullOrBlank()) {
                context.getString(R.string.feed_reposted_someone)
            } else {
                context.getString(R.string.feed_reposted_single, label)
            }
        views.retweeter.setCompoundDrawables(icon, null, null, null)
        views.retweeter.compoundDrawablePadding = dp(4)
        views.retweeter.setTextColor(colors.onSurfaceMuted)
        views.retweeter.setOnClickListener {
            handle.takeIf { it.isNotBlank() }?.let(callbacks.onMentionClick)
        }
    }

    private fun bindReply(
        row: FeedRow,
        callbacks: NativeFeedCallbacks,
        colors: NativeFeedColors,
        visible: Boolean = true,
    ) {
        val replyHandle = normalizeHandle(row.replyHandle)
        if (!visible || replyHandle.isBlank()) {
            views.reply.visibility = View.GONE
            views.reply.setOnClickListener(null)
            return
        }
        views.reply.visibility = View.VISIBLE
        views.reply.text = views.root.context.getString(R.string.feed_replying_to, replyHandle)
        views.reply.setTextColor(colors.primary)
        views.reply.setOnClickListener { boundRow?.threaded?.row?.let(callbacks.onRowClick) }
    }

    private fun bindBody(
        textView: TextView,
        moreView: TextView,
        text: String,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
        articleTitle: String? = null,
        showFullArticle: Boolean = false,
        onArticleOpen: () -> Unit = {},
    ) {
        if (!articleTitle.isNullOrBlank()) {
            textView.visibility = if (text.isBlank()) View.GONE else View.VISIBLE
            bindMentionText(textView, if (showFullArticle) text else text.take(600), colors, callbacks)
            textView.maxLines = if (showFullArticle) Int.MAX_VALUE else NativeFeedQuoteCollapsedLines
            textView.ellipsize = if (showFullArticle) null else TextUtils.TruncateAt.END
            moreView.visibility = if (showFullArticle) View.GONE else View.VISIBLE
            moreView.text = textView.context.getString(R.string.feed_article_open)
            moreView.setTextColor(colors.primary)
            moreView.setOnClickListener { onArticleOpen() }
            return
        }
        if (text.isBlank()) {
            textView.visibility = View.GONE
            moreView.visibility = View.GONE
            return
        }
        textView.visibility = View.VISIBLE
        bindMentionText(textView, text, colors, callbacks)
        val shouldClamp = nativeShouldClampBody(text)
        textView.maxLines =
            if (bodyExpanded || !shouldClamp) Int.MAX_VALUE else NativeFeedBodyCollapsedLines
        textView.ellipsize = if (bodyExpanded || !shouldClamp) null else TextUtils.TruncateAt.END
        moreView.visibility = if (shouldClamp) View.VISIBLE else View.GONE
        moreView.text =
            textView.context.getString(
                if (bodyExpanded) R.string.action_show_less else R.string.action_read_more
            )
        moreView.setTextColor(colors.primary)
        moreView.setOnClickListener {
            bodyExpanded = !bodyExpanded
            textView.maxLines = if (bodyExpanded) Int.MAX_VALUE else NativeFeedBodyCollapsedLines
            textView.ellipsize = if (bodyExpanded) null else TextUtils.TruncateAt.END
            moreView.text =
                textView.context.getString(
                    if (bodyExpanded) R.string.action_show_less else R.string.action_read_more
                )
        }
    }

    private fun bindQuote(
        row: FeedRow,
        post: SocialPostModel,
        quoteTranslation: String?,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        val item = row.item
        val quoteId = item.quoteTweetId?.trim().orEmpty()
        if (quoteId.isBlank()) {
            cancelAvatarJobsUnder(views.quote)
            views.quote.visibility = View.GONE
            views.quote.setOnClickListener(null)
            views.quoteBody.setOnClickListener(null)
            return
        }
        views.quote.visibility = View.VISIBLE
        views.quote.background =
            roundedStroke(colors.surfaceElevated, colors.borderSubtle, dp(1), dp(8))
        views.quote.setOnClickListener { callbacks.onQuoteOpen(row) }
        val quoteHandle =
            normalizeHandle(row.quoteAuthorHandle).ifBlank {
                displayNameLooksLikeHandle(row.quoteAuthorDisplayName)
            }
        val quoteDisplay =
            displayLabel(
                primary = row.quoteAuthorDisplayName,
                fallback = null,
                handle = quoteHandle,
            )
        val quoteChannelId =
            row.quoteChannelId?.takeIf { it.isNotBlank() } ?: "twitter_${quoteHandle.lowercase()}"
        val quoteTimestamp =
            item.quotePublishedAt
                .takeIf { it > 0L }
                ?.let { localizedRelativeTime(views.root.context, it) }
                .orEmpty()
        val followTarget = feedQuoteFollowTarget(row)
        val quoteTranslationPill =
            nativeTranslationPillForText(
                lang = item.quoteLang,
                sourceLang = item.quoteSourceLang,
                text = item.quoteBodyText,
                active = showTranslatedQuote && quoteTranslation != null,
                enabled = quoteTranslation != null,
            )

        bindHeader(
            header = views.quoteHeader,
            channelId = quoteChannelId,
            displayName = quoteDisplay,
            handle = quoteHandle,
            accountRegion = row.quoteAuthorAccountRegion,
            accountDetailsJson = row.quoteAuthorAccountDetailsJson,
            timestamp = quoteTimestamp,
            showFollow = followTarget != null,
            isFollowed = false,
            colors = colors,
            translation = quoteTranslationPill,
            onClick = { if (quoteHandle.isNotBlank()) callbacks.onMentionClick(quoteHandle) },
            onFollowClick = { followTarget?.let { callbacks.onFollowToggle(it.channelId, true) } },
            onTranslationClick = {
                if (quoteTranslation != null) {
                    showTranslatedQuote = !showTranslatedQuote
                    boundRow?.let { bind(it) }
                }
            },
        )

        val quoteBody =
            if (showTranslatedQuote && quoteTranslation != null) {
                quoteTranslation
            } else {
                item.quoteBodyText.orEmpty()
            }
        if (quoteBody.isBlank() && item.quoteArticleTitle.isNullOrBlank()) {
            views.quoteBody.visibility = View.GONE
            views.quoteBody.setOnClickListener(null)
        } else {
            views.quoteBody.visibility = View.VISIBLE
            views.quoteBody.setTextColor(colors.onSurface)
            views.quoteBody.movementMethod = null
            val fullArticle = !item.quoteArticleTitle.isNullOrBlank() && callbacks.showFullArticles
            views.quoteBody.text = when {
                item.quoteArticleTitle.isNullOrBlank() -> quoteBody
                fullArticle -> item.quoteArticleTitle + "\n\n" + quoteBody
                else -> item.quoteArticleTitle + "\n" + views.root.context.getString(R.string.feed_article_open)
            }
            views.quoteBody.maxLines = if (fullArticle) Int.MAX_VALUE else NativeFeedQuoteCollapsedLines
            views.quoteBody.ellipsize = if (fullArticle) null else TextUtils.TruncateAt.END
            views.quoteBody.setOnClickListener { callbacks.onQuoteOpen(row) }
        }
        bindDetails(views.quoteDetails, item.quotePollJson, item.quoteCommunityNote, colors, callbacks)
        bindQuoteMedia(row, post, colors, callbacks)
    }

    private fun bindDetails(
        container: LinearLayout,
        pollJson: String?,
        communityNote: String?,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        container.removeAllViews()
        val context = container.context
        parseFeedPoll(pollJson)?.let { poll ->
            val numbers = NumberFormat.getIntegerInstance()
            val percentages = NumberFormat.getPercentInstance().apply { maximumFractionDigits = 1 }
            container.addView(smallText(context).apply {
                text = context.getString(R.string.feed_poll_results)
                setTextColor(colors.onSurfaceMuted)
            })
            poll.choices.forEach { choice ->
                container.addView(bodyText(context).apply {
                    text = "${choice.label} · ${percentages.format(choice.percentage / 100)} (${numbers.format(choice.count)})"
                    setTextColor(colors.onSurface)
                })
                container.addView(ProgressBar(context, null, android.R.attr.progressBarStyleHorizontal).apply {
                    isIndeterminate = false
                    max = 1000
                    progress = (choice.percentage * 10).toInt()
                    progressTintList = android.content.res.ColorStateList.valueOf(colors.primary)
                    progressBackgroundTintList = android.content.res.ColorStateList.valueOf(colors.surfaceHighest)
                    importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO
                }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(6)))
            }
            val dates = DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT)
            val summary = mutableListOf(
                context.getString(R.string.feed_poll_votes, numbers.format(poll.totalVotes)),
                context.getString(R.string.feed_poll_captured, dates.format(Date(poll.capturedAt))),
            )
            poll.endsAtMs?.let { endsAt ->
                summary += context.getString(R.string.feed_poll_closes, dates.format(Date(endsAt)))
                summary += context.getString(if (poll.closedAtCapture == true)
                    R.string.feed_poll_closed_at_capture else R.string.feed_poll_open_at_capture)
            }
            container.addView(smallText(context).apply {
                text = summary.joinToString(" · ")
                setTextColor(colors.onSurfaceMuted)
            })
        }
        communityNote?.takeIf(String::isNotBlank)?.let { note ->
            container.addView(smallText(context).apply {
                text = context.getString(R.string.feed_community_note)
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(colors.onSurfaceMuted)
            })
            container.addView(bodyText(context).apply { bindMentionText(this, note, colors, callbacks) })
        }
        container.visibility = if (container.childCount == 0) View.GONE else View.VISIBLE
    }

    private fun bindQuoteMedia(
        row: FeedRow,
        post: SocialPostModel,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        val quoteMedia = post.quoteMedia?.grid
        if (quoteMedia == null || quoteMedia.mediaCount == 0) {
            views.quoteMedia.visibility = View.GONE
            views.quoteMedia.removeAllViews()
        } else {
            val parentCount = post.media.grid.mediaSetItemCount
            views.quoteMedia.visibility = View.VISIBLE
            bindMediaGrid(
                container = views.quoteMedia,
                ownerKeyPrefix = row.item.quoteTweetId.orEmpty(),
                row = row,
                grid = quoteMedia,
                gridWidthPx =
                    nativeQuoteMediaGridWidthPx(
                        mediaGridWidthPx = nativeMediaGridWidthPx(views.quoteMedia.context),
                        horizontalPaddingPx = dp(NativeFeedQuoteHorizontalPaddingDp),
                    ),
                mediaIndexOffset = parentCount,
                colors = colors,
                callbacks = callbacks,
            )
        }
    }

    private fun bindActions(
        row: FeedRow,
        post: SocialPostModel,
        shareUrl: String,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        bindActionRow(
            container = views.actionContainer,
            row = row,
            post = post,
            shareUrl = shareUrl,
            colors = colors,
            callbacks = callbacks,
        )
    }

    private fun showMenu(
        anchor: View,
        row: FeedRow,
    ) {
        val callbacks = getCallbacks()
        val context = views.root.context
        val items = mutableListOf<NativeFeedMenuItem>()
        val channelId = row.item.channelId?.trim().orEmpty()
        items += NativeFeedMenuItem(
            label = context.getString(R.string.feed_open_x_feed_settings),
            action = callbacks.onFeedSettings,
        )
        if (channelId.isNotBlank() && row.channelIsFollowed == 1) {
            items +=
                NativeFeedMenuItem(
                    label = context.getString(R.string.action_unfollow_account),
                    danger = true,
                    action = { callbacks.onRequestUnfollowConfirmation(channelId) },
                )
        }
        feedMuteMenuActions(row, callbacks.mutedChannelIds).forEach { action ->
            items +=
                NativeFeedMenuItem(
                    label =
                        context.getString(
                            if (action.isMuted) R.string.action_unmute_account_handle
                            else R.string.action_mute_account_handle,
                            action.handle,
                        ),
                    action = {
                        if (action.isMuted) {
                            callbacks.onMuteToggle(action.channelId, false)
                        } else {
                            callbacks.onRequestMuteConfirmation(action)
                        }
                    },
                )
        }
        val sourceChannelId = row.item.reposterChannelId?.takeIf { it.isNotBlank() } ?: channelId
        if (sourceChannelId.isNotBlank()) {
            val enabled = callbacks.repostsEnabled(sourceChannelId)
            items.add(0, NativeFeedMenuItem(
                label = context.getString(
                    if (enabled) R.string.feed_turn_off_retweets else R.string.feed_turn_on_retweets,
                ),
                action = { callbacks.onRepostsToggle(sourceChannelId, !enabled) },
            ))
        }
        showNativeFeedPopup(anchor, getColors(), items)
    }

    private fun threadAncestorActions(
        post: SocialPostModel,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ): LinearLayout {
        val context = views.root.context
        val row = post.row
        val shareUrl = feedShareUrl(row).trim()
        return LinearLayout(context).apply {
            tag = nativeThreadActionsTag(row.item.tweetId)
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            bindActionRow(
                container = this,
                row = row,
                post = post,
                shareUrl = shareUrl,
                colors = colors,
                callbacks = callbacks,
            )
        }
    }

    private fun bindActionRow(
        container: LinearLayout,
        row: FeedRow,
        post: SocialPostModel,
        shareUrl: String,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        val canOpenExternal = shareUrl.isNotBlank()
        container.removeAllViews()
        // Reply, like, bookmark and share lead; open and the post menu trail.
        // The outer buttons pull into the card padding so icons line up with text.
        NativeFeedLeadingActions.forEachIndexed { index, action ->
            val slot = FrameLayout(views.root.context)
            slot.addView(
                actionButton(action, row, post, shareUrl, canOpenExternal, colors, callbacks),
                FrameLayout.LayoutParams(dp(44), dp(40), Gravity.START or Gravity.CENTER_VERTICAL),
            )
            container.addView(
                slot,
                LinearLayout.LayoutParams(0, dp(40), 1f).apply {
                    if (index == 0) marginStart = -dp(10)
                },
            )
        }
        NativeFeedTrailingActions.forEach { action ->
            val button = actionButton(action, row, post, shareUrl, canOpenExternal, colors, callbacks)
            container.addView(
                button,
                LinearLayout.LayoutParams(dp(44), dp(40)).apply {
                    if (action == NativeFeedTrailingActions.last()) marginEnd = -dp(10)
                },
            )
        }
    }

    private fun actionButton(
        action: NativeFeedPrimaryAction,
        row: FeedRow,
        post: SocialPostModel,
        shareUrl: String,
        canOpenExternal: Boolean,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ): ImageButton {
        val button = actionIconButton(views.root.context, colors)
        button.contentDescription = action.contentDescription(views.root.context, post)
        button.isEnabled =
            when (action) {
                NativeFeedPrimaryAction.Share, NativeFeedPrimaryAction.External -> canOpenExternal
                NativeFeedPrimaryAction.Reply,
                NativeFeedPrimaryAction.Like,
                NativeFeedPrimaryAction.Bookmark,
                NativeFeedPrimaryAction.More -> true
            }
        val selected =
            when (action) {
                NativeFeedPrimaryAction.Like -> post.actions.isLiked
                NativeFeedPrimaryAction.Bookmark -> post.actions.isBookmarked
                else -> false
            }
        button.setImageResource(action.iconRes(selected))
        button.setColorFilter(
            when {
                !button.isEnabled -> colors.onSurfaceFaint
                selected -> colors.primary
                else -> colors.onSurfaceMuted
            }
        )
        button.setOnClickListener {
            when (action) {
                NativeFeedPrimaryAction.Reply -> {
                    if (android.animation.ValueAnimator.areAnimatorsEnabled()) {
                        button.animate().cancel()
                        button.scaleX = 0.9f
                        button.scaleY = 0.9f
                        button.animate().scaleX(1f).scaleY(1f).setDuration(160).start()
                    }
                    callbacks.onQuoteOpen(row)
                }
                NativeFeedPrimaryAction.External -> openExternalUrl(views.root.context, shareUrl)
                NativeFeedPrimaryAction.Share ->
                    sharePlainText(
                        views.root.context,
                        shareUrl,
                        callbacks.useEmbedFriendlyShareLinks,
                    )
                NativeFeedPrimaryAction.Like ->
                    callbacks.onLikeToggle(row.item.tweetId, row.isLiked == 0)
                NativeFeedPrimaryAction.Bookmark -> callbacks.onBookmarkToggle(row)
                NativeFeedPrimaryAction.More -> showMenu(button, row)
            }
        }
        return button
    }

    private fun threadCapsulePostCount(threaded: ThreadedFeedRow): Int = threaded.chain.size + 1

    private fun threadCapsulePeopleCount(threaded: ThreadedFeedRow): Int {
        val handles = linkedSetOf<String>()
        (threaded.chain + threaded.row).forEach { row ->
            normalizeHandle(row.authorHandle).takeIf { it.isNotBlank() }?.let(handles::add)
        }
        return handles.size
    }

    private fun bindThreadCapsuleAvatars(threaded: ThreadedFeedRow, colors: NativeFeedColors) {
        cancelAvatarJobsUnder(views.threadCapsuleAvatars)
        views.threadCapsuleAvatars.removeAllViews()

        val participants = threadCapsuleParticipantRows(threaded).take(3)
        views.threadCapsuleAvatars.visibility =
            if (participants.isEmpty()) View.GONE else View.VISIBLE
        participants.forEachIndexed { index, row ->
            val avatar =
                ImageView(views.root.context).apply {
                    scaleType = ImageView.ScaleType.CENTER_CROP
                    background = roundedFill(colors.surfaceVariant, dp(999))
                    clipToOutline = true
                }
            loadAvatar(imageView = avatar, channelId = row.item.channelId.orEmpty())
            views.threadCapsuleAvatars.addView(
                avatar,
                LinearLayout.LayoutParams(dp(20), dp(20)).apply {
                    if (index > 0) marginStart = -dp(6)
                },
            )
        }
    }

    private fun threadCapsuleParticipantRows(threaded: ThreadedFeedRow): List<FeedRow> {
        val seenHandles = linkedSetOf<String>()
        return (threaded.chain + threaded.row).filter { row ->
            val handle = normalizeHandle(row.authorHandle)
            handle.isNotBlank() && seenHandles.add(handle)
        }
    }

    private fun bindHeader(
        header: NativeIdentityHeaderViews,
        channelId: String,
        displayName: String,
        handle: String,
        accountRegion: String? = null,
        accountDetailsJson: String? = null,
        timestamp: String,
        showFollow: Boolean,
        isFollowed: Boolean,
        colors: NativeFeedColors,
        translation: NativeTranslationPill? = null,
        onClick: () -> Unit,
        onFollowClick: () -> Unit,
        onTranslationClick: () -> Unit = {},
    ) {
        header.root.setOnClickListener { onClick() }
        header.avatar.setOnClickListener { onClick() }
        loadAvatar(header.avatar, channelId)
        val isX = channelId.startsWith("twitter_")
        bindNativeAccountBadge(header.accountBadge, displayName.ifBlank { handle },
            accountRegion.takeIf { isX }, accountDetailsJson.takeIf { isX }, colors)
        header.name.text = displayName.ifBlank { handle }
        header.name.setTextColor(colors.onSurface)
        val normalizedHandle = normalizeHandle(handle)
        val handleLabel = if (normalizedHandle.isBlank()) "" else
            "@$normalizedHandle"
        header.meta.text = handleLabel
        header.meta.contentDescription = handleLabel
        header.meta.setTextColor(colors.onSurfaceHandle)
        header.date.text = if (timestamp.isBlank()) "" else "· $timestamp"
        header.date.visibility = if (timestamp.isBlank()) View.GONE else View.VISIBLE
        header.date.setTextColor(colors.onSurfaceMuted)
        bindTranslationPill(header, translation, colors, onTranslationClick)
        header.follow.visibility = if (showFollow) View.VISIBLE else View.GONE
        header.follow.text =
            views.root.context.getString(
                if (isFollowed) R.string.action_following else R.string.action_follow
            )
        header.follow.setTextColor(if (isFollowed) colors.onSurface else colors.onPrimary)
        header.follow.background =
            roundedFill(if (isFollowed) colors.surfaceHighest else colors.primary, dp(999))
        header.follow.setOnClickListener { onFollowClick() }
    }

    private fun bindTranslationPill(
        header: NativeIdentityHeaderViews,
        translation: NativeTranslationPill?,
        colors: NativeFeedColors,
        onTranslationClick: () -> Unit,
    ) {
        if (translation == null) {
            header.translate.visibility = View.GONE
            header.translate.setOnClickListener(null)
            return
        }
        header.translate.visibility = View.VISIBLE
        header.translate.isEnabled = translation.enabled
        header.translate.alpha = if (translation.enabled) 1f else 0.65f
        header.translate.contentDescription =
            header.root.context.getString(R.string.settings_auto_translate)
        header.translateIcon.setColorFilter(
            if (translation.active) colors.primary else colors.onSurfaceMuted
        )
        header.translateLabel.text = if (translation.active) translation.sourceLangLabel else ""
        header.translateLabel.visibility =
            if (translation.active && translation.sourceLangLabel.isNotBlank()) {
                View.VISIBLE
            } else {
                View.GONE
            }
        header.translateLabel.setTextColor(colors.primary)
        header.translate.setOnClickListener { if (translation.enabled) onTranslationClick() }
    }

    private fun bindMentionText(
        textView: TextView,
        text: String,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        textView.setTextColor(colors.onSurface)
        textView.setLinkTextColor(colors.primary)
        textView.highlightColor = Color.TRANSPARENT
        textView.movementMethod = LinkMovementMethod.getInstance()
        textView.text =
            clickableText(
                raw = text,
                linkColor = colors.primary,
                onMentionClick = callbacks.onMentionClick,
                onUrlClick = { url -> openExternalUrl(textView.context, url) },
            )
    }

    private fun bindMediaGrid(
        container: LinearLayout,
        ownerKeyPrefix: String,
        row: FeedRow,
        grid: FeedMediaGridModel,
        gridWidthPx: Int = nativeMediaGridWidthPx(container.context),
        mediaIndexOffset: Int,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        container.removeAllViews()
        if (grid.mediaCount == 0) {
            container.visibility = View.GONE
            return
        }
        container.visibility = View.VISIBLE
        if (grid.mediaCount == 1) {
            val cell = grid.cells.first()
            val aspect = nativeStableSingleMediaAspectRatio(cell)
            val dimensions = nativeSingleMediaDimensions(gridWidthPx, aspect)
            val frame =
                FrameLayout(container.context).apply {
                    clipToOutline = true
                    background = roundedFill(colors.surface, dp(8))
                }
            frame.layoutParams =
                LinearLayout.LayoutParams(dimensions.widthPx, dimensions.heightPx).apply {
                    gravity = Gravity.START
                }
            bindMediaCell(
                parent = frame,
                ownerKey = "$ownerKeyPrefix:0",
                row = row,
                grid = grid,
                cell = cell,
                mediaIndex = feedMediaViewerIndex(grid, 0, mediaIndexOffset),
                isSingle = true,
                imageDimensions = dimensions,
                colors = colors,
                callbacks = callbacks,
            )
            container.addView(frame)
        } else {
            val context = container.context
            val gridWidth = gridWidthPx
            val gap = dp(2)
            val displayCells = grid.cells
            val cellAspectRatios = displayCells.map(::nativeStableSingleMediaAspectRatio)
            val preferredRowHeight =
                nativeMultiMediaCellDimensions(cellAspectRatios, 0, gridWidth).heightPx
            val widestAspectRatio = cellAspectRatios.maxOrNull()?.takeIf { it > 0f } ?: 1f
            val rowHeight =
                minOf(preferredRowHeight, (gridWidth / widestAspectRatio).toInt())
                    .coerceAtLeast(1)
            val dimensions = cellAspectRatios.map { ratio ->
                NativeMediaDimensions(
                    widthPx = (rowHeight * ratio).toInt().coerceAtLeast(1),
                    heightPx = rowHeight,
                )
            }
            val rowWidth = dimensions.sumOf { it.widthPx } + gap * (displayCells.size - 1)
            // Rows wider than the post show one image at a time with the next peeking in.
            val carousel = rowWidth > gridWidth
            val slotWidth = (gridWidth - dp(48)).coerceAtLeast(1)
            val carouselHeight =
                minOf(dp(NativeSingleMediaMaxHeightDp), (slotWidth / widestAspectRatio).toInt()).coerceAtLeast(1)
            val imageDimensions = if (carousel) {
                cellAspectRatios.map { ratio ->
                    NativeMediaDimensions(
                        widthPx = minOf(slotWidth, (carouselHeight * ratio).toInt()).coerceAtLeast(1),
                        heightPx = carouselHeight,
                    )
                }
            } else dimensions
            fun frameFor(
                index: Int,
                cell: FeedMediaCellModel,
                imageDimensions: NativeMediaDimensions,
            ): FrameLayout {
                val frame =
                    FrameLayout(container.context).apply {
                        setBackgroundColor(colors.surface)
                        clipToOutline = true
                        background = roundedFill(colors.surface, dp(8))
                    }
                bindMediaCell(
                    parent = frame,
                    ownerKey = "$ownerKeyPrefix:$index",
                    row = row,
                    grid = grid,
                    cell = cell,
                    mediaIndex = feedMediaViewerIndex(grid, index, mediaIndexOffset),
                    imageDimensions = imageDimensions,
                    preserveFullImage = true,
                    colors = colors,
                    callbacks = callbacks,
                )
                return frame
            }

            val rowLayout = LinearLayout(context).apply { orientation = LinearLayout.HORIZONTAL }
            displayCells.forEachIndexed { index, cell ->
                rowLayout.addView(
                    frameFor(index, cell, imageDimensions[index]),
                    LinearLayout.LayoutParams(dimensions[index].widthPx, rowHeight)
                        .apply { if (index > 0) marginStart = gap },
                )
            }
            val scroller = MediaRowScrollView(context).apply {
                isHorizontalScrollBarEnabled = false
                layoutDirection = View.LAYOUT_DIRECTION_LTR
                addView(rowLayout, ViewGroup.LayoutParams(rowWidth, rowHeight))
            }
            val frame = FrameLayout(context)
            frame.addView(scroller, FrameLayout.LayoutParams(gridWidth, rowHeight))
            val frameParams = LinearLayout.LayoutParams(gridWidth, rowHeight)
            if (carousel) {
                // Repeated steps continue from the pending destination, not a midway position.
                var scrollTarget: Int? = null
                var fitted = grid.sliced
                var contentWidth = rowWidth
                val tiles = (0 until rowLayout.childCount).map(rowLayout::getChildAt)
                scroller.setOnTouchListener { _, event ->
                    if (event.actionMasked == MotionEvent.ACTION_DOWN) scrollTarget = null
                    false
                }
                // Each step focuses the neighbouring image at the left edge. Going back
                // from a partly scrolled image first realigns that image.
                fun stepTarget(from: Int, direction: Int): Int {
                    val end = (contentWidth - gridWidth).coerceAtLeast(0)
                    val current = tiles.indexOfLast { it.left <= from + 1 }.coerceAtLeast(0)
                    val index =
                        if (direction < 0 && from > tiles[current].left + 1) current else current + direction
                    return minOf(end, tiles.getOrNull(index.coerceAtLeast(0))?.left ?: end)
                }
                fun navigationButton(direction: Int): TextView = TextView(context).apply {
                    text = if (direction < 0) "‹" else "›"
                    textSize = 26f
                    gravity = Gravity.CENTER
                    setTextColor(Color.WHITE)
                    background = roundedFill(Color.argb(165, 20, 20, 20), dp(18))
                    contentDescription = context.getString(
                        if (direction < 0) R.string.action_previous else R.string.action_next,
                    )
                    isFocusable = true
                    setOnClickListener {
                        val position = stepTarget(scrollTarget ?: scroller.scrollX, direction)
                        scrollTarget = position
                        scroller.smoothScrollTo(position, 0)
                    }
                }
                val previous = navigationButton(-1)
                val next = navigationButton(1)
                val counter = TextView(context).apply {
                    textSize = 12f
                    setTextColor(Color.WHITE)
                    background = roundedFill(Color.argb(165, 20, 20, 20), dp(999))
                    setPadding(dp(8), dp(2), dp(8), dp(2))
                }
                val fit = ImageView(context).apply {
                    scaleType = ImageView.ScaleType.CENTER
                    imageTintList = ColorStateList.valueOf(Color.WHITE)
                    background = roundedFill(Color.argb(165, 20, 20, 20), dp(16))
                    isFocusable = true
                }
                frame.addView(previous, FrameLayout.LayoutParams(dp(36), dp(36), Gravity.START or Gravity.CENTER_VERTICAL))
                frame.addView(next, FrameLayout.LayoutParams(dp(36), dp(36), Gravity.END or Gravity.CENTER_VERTICAL))
                frame.addView(
                    counter,
                    FrameLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT, Gravity.TOP or Gravity.END)
                        .apply { setMargins(dp(6), dp(6), dp(6), dp(6)) },
                )
                frame.addView(
                    fit,
                    FrameLayout.LayoutParams(dp(32), dp(32), Gravity.BOTTOM or Gravity.END)
                        .apply { setMargins(dp(6), dp(6), dp(6), dp(6)) },
                )
                fun updateNavigation() {
                    previous.isEnabled = scroller.scrollX > 0
                    next.isEnabled = scroller.scrollX < contentWidth - gridWidth
                    previous.alpha = if (previous.isEnabled) 1f else 0.4f
                    next.alpha = if (next.isEnabled) 1f else 0.4f
                    val index = tiles.indexOfFirst { (it.left + it.right) / 2 > scroller.scrollX }
                    counter.text = "${if (index < 0) tiles.size else index + 1} / ${tiles.size}"
                }
                // Fitting shrinks the whole row to the post width so sliced pictures read as one image.
                fun applyFit() {
                    val height = if (fitted) {
                        ((gridWidth - gap * (tiles.size - 1)) / cellAspectRatios.sum()).toInt().coerceAtLeast(1)
                    } else carouselHeight
                    tiles.forEachIndexed { index, tile ->
                        tile.layoutParams = (tile.layoutParams as LinearLayout.LayoutParams).apply {
                            width = if (fitted) (height * cellAspectRatios[index]).toInt().coerceAtLeast(1) else slotWidth
                            this.height = height
                        }
                    }
                    contentWidth = if (fitted) gridWidth else slotWidth * tiles.size + gap * (tiles.size - 1)
                    rowLayout.layoutParams = rowLayout.layoutParams.apply {
                        width = contentWidth
                        this.height = height
                    }
                    scroller.layoutParams = scroller.layoutParams.apply { this.height = height }
                    frame.layoutParams = frameParams.apply { this.height = height }
                    scrollTarget = null
                    scroller.scrollTo(0, 0)
                    listOf(previous, next, counter).forEach { it.visibility = if (fitted) View.GONE else View.VISIBLE }
                    fit.setImageResource(if (fitted) R.drawable.ic_feed_zoom_out_map_24 else R.drawable.ic_feed_zoom_in_map_24)
                    fit.contentDescription = context.getString(
                        if (fitted) R.string.feed_media_show_one else R.string.feed_media_show_all,
                    )
                    fit.tooltipText = fit.contentDescription
                    updateNavigation()
                }
                fit.setOnClickListener {
                    fitted = !fitted
                    applyFit()
                }
                scroller.setOnScrollChangeListener { _, scrollX, _, _, _ ->
                    if (scrollX == scrollTarget) scrollTarget = null
                    updateNavigation()
                    (itemView.parent as? RecyclerView)?.let(inlineVideoManager::selectFrom)
                }
                scroller.snapTarget = { from, direction ->
                    if (direction != 0) {
                        stepTarget(from, direction)
                    } else {
                        val end = (contentWidth - gridWidth).coerceAtLeast(0)
                        tiles.map { minOf(it.left, end) }.minBy { abs(it - from) }
                    }
                }
                scroller.doOnLayout { updateNavigation() }
                applyFit()
            }
            container.addView(frame, frameParams)
        }
        if (grid.taggedAccounts.isNotEmpty()) {
            container.addView(
                taggedAccountsRow(container.context, grid.taggedAccounts, colors, callbacks),
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                    topMargin = dp(2)
                },
            )
        }
    }

    private fun taggedAccountsRow(
        context: Context,
        accounts: List<FeedTaggedAccount>,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ): TextView {
        val first = accounts.first().let { it.name ?: "@${it.handle}" }
        val icon =
            context.getDrawable(R.drawable.ic_feed_person_24)?.mutate()?.apply {
                setTint(colors.onSurfaceMuted)
                setBounds(0, 0, dp(16), dp(16))
            }
        return smallText(context).apply {
            text =
                when (accounts.size) {
                    1 -> first
                    2 -> context.getString(R.string.feed_tagged_one_other, first)
                    else -> context.getString(R.string.feed_tagged_many_others, first, accounts.size - 1)
                }
            textSize = 13f
            contentDescription = context.getString(R.string.feed_tagged_in_this_post) + ": " + text
            setTextColor(colors.onSurfaceMuted)
            setCompoundDrawables(icon, null, null, null)
            compoundDrawablePadding = dp(4)
            setOnClickListener { anchor ->
                showNativeFeedPopup(
                    anchor,
                    colors,
                    accounts.map { account ->
                        NativeFeedMenuItem(
                            label = account.name?.let { "$it @${account.handle}" } ?: "@${account.handle}",
                            bindAvatar = { loadAvatar(it, "twitter_${account.handle.lowercase()}") },
                            action = { callbacks.onMentionClick(account.handle) },
                        )
                    },
                    onDismiss = ::cancelAvatarJobsUnder,
                )
            }
        }
    }

    @androidx.annotation.OptIn(markerClass = [UnstableApi::class])
    private fun bindMediaCell(
        parent: FrameLayout,
        ownerKey: String,
        row: FeedRow,
        grid: FeedMediaGridModel,
        cell: FeedMediaCellModel,
        mediaIndex: Int?,
        isSingle: Boolean = false,
        preserveFullImage: Boolean = false,
        imageDimensions: NativeMediaDimensions,
        colors: NativeFeedColors,
        callbacks: NativeFeedCallbacks,
    ) {
        val image =
            ImageView(parent.context).apply {
                scaleType =
                    nativeMediaScaleTypeFor(
                        cell.descriptor,
                        isSingle = isSingle,
                        preserveFullImage = preserveFullImage,
                    )
                setBackgroundColor(if (isSingle) Color.TRANSPARENT else colors.surface)
            }
        parent.addView(
            image,
            FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            ),
        )
        loadMediaImage(
            image,
            cell.artworkUri(),
            imageDimensions.widthPx,
            imageDimensions.heightPx,
        )

        if (cell.descriptor.isVideo) {
            val playerView =
                // Texture surface: a SurfaceView ignores alpha and would cover the poster in black until the first frame.
                createComposePlayerView(parent.context).apply {
                    resizeMode = AspectRatioFrameLayout.RESIZE_MODE_FIT
                    background = null
                    setShutterBackgroundColor(Color.TRANSPARENT)
                    visibility = View.GONE
                    alpha = 0f
                }
            parent.addView(
                playerView,
                FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT,
                    ViewGroup.LayoutParams.MATCH_PARENT,
                ),
            )
            val streamUri = cell.streamUri()
            if (streamUri !is MediaUri.Missing) {
                val slot =
                    NativeVideoSlot(
                        key = ownerKey,
                        streamUri = streamUri,
                        container = parent,
                        playerView = playerView,
                        poster = image,
                    )
                videoSlots += slot
            }
        }

        if (mediaIndex == null) {
            parent.setOnClickListener(null)
        } else {
            parent.setOnClickListener { callbacks.onMediaOpen(row, mediaIndex, grid) }
        }
    }

    private fun loadAvatar(imageView: ImageView, channelId: String) {
        val requestKey = "avatar:${channelId.trim()}"
        imageView.tag = requestKey
        avatarJobs.remove(imageView)?.cancel()
        avatarRequests.remove(imageView)?.dispose()
        // The card shares surfaceVariant, so the empty circle needs its own fill and icon.
        imageView.background = roundedFill(getColors().surface, dp(999))
        imageView.setImageDrawable(avatarPlaceholder(imageView.context))

        if (channelId.isBlank()) return

        avatarJobs[imageView] =
            scope.launch {
                mediaResolvers.avatarForChannelFlow(channelId).collect { resolved ->
                    if (imageView.tag != requestKey) return@collect
                    loadAvatarUri(imageView, resolved)
                }
            }
    }

    private fun loadAvatarUri(imageView: ImageView, uri: MediaUri) {
        avatarRequests.remove(imageView)?.dispose()
        val placeholder = avatarPlaceholder(imageView.context)
        val request =
            buildMediaImageRequest(
                    context = imageView.context,
                    uri = uri,
                    widthPx = dp(48),
                    heightPx = dp(48),
                )
                ?.newBuilder(imageView.context)
                ?.placeholder(placeholder)
                ?.error(placeholder)
                ?.target(ImageViewTarget(imageView))
                ?.build()
        if (request != null) {
            avatarRequests[imageView] = imageLoader.enqueue(request)
        } else {
            imageView.setImageDrawable(placeholder)
        }
    }

    private fun avatarPlaceholder(context: android.content.Context): android.graphics.drawable.Drawable? =
        context.getDrawable(R.drawable.ic_feed_person_24)?.mutate()?.let { icon ->
            icon.setTint(getColors().onSurfaceFaint)
            android.graphics.drawable.InsetDrawable(icon, dp(9))
        }

    private fun cancelAvatarJobs() {
        avatarJobs.values.forEach { it.cancel() }
        avatarJobs.clear()
        avatarRequests.values.forEach { it.dispose() }
        avatarRequests.clear()
    }

    private fun cancelAvatarJobsUnder(view: View) {
        if (view is ImageView) {
            avatarJobs.remove(view)?.cancel()
            avatarRequests.remove(view)?.dispose()
        }
        if (view is ViewGroup) {
            for (index in 0 until view.childCount) {
                cancelAvatarJobsUnder(view.getChildAt(index))
            }
        }
    }

    private fun loadMediaImage(imageView: ImageView, uri: MediaUri, widthPx: Int, heightPx: Int) {
        val request =
            buildMediaImageRequest(
                    context = imageView.context,
                    uri = uri,
                    widthPx =
                        widthPx.takeIf { it > 0 } ?: imageView.resources.displayMetrics.widthPixels,
                    heightPx =
                        heightPx.takeIf { it > 0 } ?: imageView.resources.displayMetrics.widthPixels,
                )
                ?.newBuilder(imageView.context)
                ?.target(ImageViewTarget(imageView))
                ?.build()
        if (request != null) {
            imageLoader.enqueue(request)
        } else {
            imageView.setImageDrawable(null)
            imageView.setBackgroundColor(getColors().surfaceVariant)
        }
    }
}

/** Settles drags and flings on an image boundary so the row behaves like a pager. */
private class MediaRowScrollView(context: Context) : HorizontalScrollView(context) {
    var snapTarget: ((from: Int, direction: Int) -> Int)? = null
    private var flung = false

    override fun fling(velocityX: Int) {
        val snap = snapTarget ?: return super.fling(velocityX)
        flung = true
        smoothScrollTo(snap(scrollX, velocityX.sign), 0)
    }

    @SuppressLint("ClickableViewAccessibility")
    override fun onTouchEvent(event: MotionEvent): Boolean {
        if (event.actionMasked == MotionEvent.ACTION_DOWN) flung = false
        val handled = super.onTouchEvent(event)
        val snap = snapTarget
        val released = event.actionMasked == MotionEvent.ACTION_UP || event.actionMasked == MotionEvent.ACTION_CANCEL
        if (snap != null && released && !flung) smoothScrollTo(snap(scrollX, 0), 0)
        return handled
    }
}
