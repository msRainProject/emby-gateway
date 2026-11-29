package library

import (
	"strings"

	"relay/internal/storage"
)

// Suggestion represents a conservative auto-mapping recommendation for an upstream Emby library.
type Suggestion struct {
	VirtualLibraryID string
	Confidence       float64
	Reason           string
	AutoMap          bool
}

var (
	animeKeywords = []string{
		"anime", "动漫", "动画", "番剧", "日漫", "国漫", "新番", "剧场版动画", "动画电影", "animation",
	}
	documentaryKeywords = []string{
		"documentary", "documentaries", "纪录片", "记录片", "纪实", "bbc纪录片", "bbc documentary", "国家地理", "探索频道",
	}
	varietyKeywords = []string{
		"variety", "综艺", "真人秀", "脱口秀", "晚会", "访谈",
	}
	ambiguousSkipKeywords = []string{
		"music", "音乐", "演唱会", "concert", "music video", "音乐mv", "playlist", "播放列表",
		"collection", "boxset", "合集", "专题", "收藏", "混剪", "短视频", "短剧",
		"adult", "jav", "nsfw", "18+", "里区", "里番", "写真", "未分类", "综合", "mixed",
		"audiobook", "有声书", "podcast", "播客", "book", "书籍", "photo", "相册",
	}
	movieNameKeywords = []string{
		"movie", "movies", "film", "films", "电影", "影片", "院线", "华语电影", "欧美电影",
		"外语电影", "港台电影", "4k电影", "原盘", "remux", "蓝光", "cinema",
	}
	tvNameKeywords = []string{
		"tv show", "tv shows", "series", "drama", "电视剧", "剧集", "连续剧",
		"美剧", "日剧", "韩剧", "日韩剧", "国产剧", "华语剧", "英剧", "港剧", "台剧", "港台剧", "欧美剧",
	}
)

// SuggestMapping conservatively recommends a target VirtualLibrary for an upstream Emby library.
// Per design rules:
//   - Ambiguous/mixed/music/boxset libraries are NEVER auto-classified; they stay unmapped for admin review.
//   - Libraries explicitly naming Anime, Documentary, or Variety are suggested to those categories
//     even if upstream Emby reports generic CollectionType ("movies" or "tvshows").
//   - Standard "movies" and "tvshows" CollectionTypes without special-genre keywords auto-map with high confidence.
func SuggestMapping(upLibName, collectionType string, vlibs []storage.VirtualLibrary) Suggestion {
	nameLower := strings.ToLower(strings.TrimSpace(upLibName))
	ctLower := strings.ToLower(strings.TrimSpace(collectionType))

	findByCategory := func(cat string) (storage.VirtualLibrary, bool) {
		for _, vl := range vlibs {
			if strings.EqualFold(vl.MediaCategory, cat) {
				return vl, true
			}
		}
		for _, vl := range vlibs {
			if strings.EqualFold(vl.Slug, cat) {
				return vl, true
			}
		}
		return storage.VirtualLibrary{}, false
	}

	// 1. Do not auto-classify non-video or explicitly ambiguous/mixed collections.
	switch ctLower {
	case "music", "musicvideos", "books", "photos", "boxsets", "playlists", "homevideos", "folders", "livetv":
		return Suggestion{Reason: "non_standard_collection_type:" + ctLower}
	}
	if containsAny(nameLower, ambiguousSkipKeywords) {
		return Suggestion{Reason: "ambiguous_requires_manual_review"}
	}

	// 2. Check explicit special genre signals BEFORE generic CollectionType so
	// Anime / Documentary / Variety libraries are never miscategorized as generic Movies/TV Shows.
	if containsAny(nameLower, animeKeywords) {
		if vl, ok := findByCategory("anime"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.92,
				Reason:           "keyword:anime",
				AutoMap:          vl.Enabled,
			}
		}
		return Suggestion{Reason: "keyword:anime_no_target_vlib"}
	}
	if containsAny(nameLower, documentaryKeywords) {
		if vl, ok := findByCategory("documentary"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.92,
				Reason:           "keyword:documentary",
				AutoMap:          vl.Enabled,
			}
		}
		return Suggestion{Reason: "keyword:documentary_no_target_vlib"}
	}
	if containsAny(nameLower, varietyKeywords) {
		if vl, ok := findByCategory("variety"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.92,
				Reason:           "keyword:variety",
				AutoMap:          vl.Enabled,
			}
		}
		return Suggestion{Reason: "keyword:variety_no_target_vlib"}
	}

	// 3. Explicit Emby CollectionType for Movies / TV Shows.
	if ctLower == "movies" {
		if vl, ok := findByCategory("movies"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.95,
				Reason:           "collection_type:movies",
				AutoMap:          vl.Enabled,
			}
		}
	}
	if ctLower == "tvshows" {
		if vl, ok := findByCategory("tvshows"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.95,
				Reason:           "collection_type:tvshows",
				AutoMap:          vl.Enabled,
			}
		}
	}

	// 4. Conservative name-based fallback when CollectionType is empty or "mixed".
	// Only suggest if it matches strictly one of Movies or TV Shows (never both).
	isMovieName := containsAny(nameLower, movieNameKeywords)
	isTVName := containsAny(nameLower, tvNameKeywords)
	if isMovieName && !isTVName {
		if vl, ok := findByCategory("movies"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.86,
				Reason:           "name:movies",
				AutoMap:          vl.Enabled,
			}
		}
	}
	if isTVName && !isMovieName {
		if vl, ok := findByCategory("tvshows"); ok {
			return Suggestion{
				VirtualLibraryID: vl.ID,
				Confidence:       0.86,
				Reason:           "name:tvshows",
				AutoMap:          vl.Enabled,
			}
		}
	}

	return Suggestion{Reason: "unclassified_manual_review"}
}

func containsAny(text string, needles []string) bool {
	if text == "" {
		return false
	}
	for _, n := range needles {
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}
