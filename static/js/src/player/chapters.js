// Chapters come from yt-dlp metadata. A hidden "chapters" text track lets
// Media Chrome split the time range into chapter segments.
export function readChapters(root) {
  let raw = []
  try {
    raw = JSON.parse((root && root.dataset.chapters) || '[]')
  } catch (_) {
    return []
  }
  if (!Array.isArray(raw)) return []
  return raw.map(function (chapter) {
    return {
      start: Number(chapter.start_time),
      end: Number(chapter.end_time),
      title: String(chapter.title || ''),
    }
  }).filter(function (chapter) {
    return Number.isFinite(chapter.start) && Number.isFinite(chapter.end) && chapter.end > chapter.start
  }).sort(function (a, b) { return a.start - b.start })
}

export function initChapters(video, chapters) {
  if (!video || !chapters.length || typeof video.addTextTrack !== 'function' || typeof window.VTTCue !== 'function') return
  const track = video.addTextTrack('chapters')
  track.mode = 'hidden'
  chapters.forEach(function (chapter) {
    track.addCue(new window.VTTCue(chapter.start, chapter.end, chapter.title))
  })
}

export function findChapterAtTime(chapters, timeSeconds) {
  const time = Number(timeSeconds)
  if (!Number.isFinite(time) || !Array.isArray(chapters)) return null
  for (let i = 0; i < chapters.length; i += 1) {
    const chapter = chapters[i]
    if (time >= chapter.start && (time < chapter.end || (i === chapters.length - 1 && time <= chapter.end))) return chapter
  }
  return null
}
