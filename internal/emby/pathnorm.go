package emby

import (
	"context"
	"net/http"
	"strings"
)

type prefixCtxKey struct{}
type origPathCtxKey struct{}

// URLPrefixFromContext returns "/emby" if the original request used the /emby prefix, else "".
func URLPrefixFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(prefixCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// OriginalPathFromContext returns the raw pre-normalized request path (never including query params).
func OriginalPathFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(origPathCtxKey{}).(string); ok {
		return v
	}
	return ""
}

func collapseRepeatedSlashes(p string) string {
	if !strings.Contains(p, "//") {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	prevSlash := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '/' {
			if prevSlash {
				continue
			}
			prevSlash = true
		} else {
			prevSlash = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasASCIIPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

// NormalizeEmbyPath canonicalizes optional /emby prefix (including repeated /emby/emby/
// prefixes produced when clients prepend /emby onto Relay-rewritten DirectStreamUrl/DeliveryUrl)
// and case-insensitive static Emby route segments (e.g., /emby/videos/{id}/original.mkv ->
// /Videos/{id}/original.mkv) while strictly preserving the exact case of dynamic identifiers
// ({UserId}, {ItemId}, {MediaSourceId}, etc.).
// Non-Emby routes (/api/*, /admin/*, /account/*, /_app/*, /) are left untouched.
func NormalizeEmbyPath(rawPath string) (canonicalPath string, usedEmbyPrefix bool, isEmbyRoute bool) {
	if rawPath == "" || rawPath == "/" {
		return rawPath, false, false
	}

	trimmed := collapseRepeatedSlashes(rawPath)
	lower := strings.ToLower(trimmed)

	// Explicitly leave Relay Web UI & Admin API routes untouched.
	if lower == "/admin" || strings.HasPrefix(lower, "/admin/") ||
		lower == "/account" || strings.HasPrefix(lower, "/account/") ||
		lower == "/api" || strings.HasPrefix(lower, "/api/") ||
		strings.HasPrefix(lower, "/_app/") || lower == "/favicon.ico" || lower == "/favicon.svg" {
		return rawPath, false, false
	}

	// Strip one or more leading /emby prefixes in O(n) time without reallocating per hop.
	for hasASCIIPrefixFold(trimmed, "/emby") {
		if len(trimmed) == len("/emby") {
			return "/", true, true
		}
		if trimmed[len("/emby")] != '/' {
			break
		}
		usedEmbyPrefix = true
		trimmed = trimmed[len("/emby"):]
	}

	segs := strings.Split(strings.TrimPrefix(trimmed, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return rawPath, usedEmbyPrefix, usedEmbyPrefix
	}

	// Canonicalize static segments based on Emby REST API grammar while preserving ID case.
	s0 := strings.ToLower(segs[0])
	switch s0 {
	case "system":
		segs[0] = "System"
		if len(segs) >= 2 {
			switch strings.ToLower(segs[1]) {
			case "info":
				segs[1] = "Info"
				if len(segs) >= 3 && strings.EqualFold(segs[2], "public") {
					segs[2] = "Public"
				}
			case "ping":
				segs[1] = "Ping"
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "users":
		segs[0] = "Users"
		if len(segs) >= 2 {
			switch strings.ToLower(segs[1]) {
			case "authenticatebyname":
				segs[1] = "AuthenticateByName"
			case "me":
				segs[1] = "Me"
			case "public":
				segs[1] = "Public"
			default:
				// segs[1] is {UserId} — preserve exact case!
				if len(segs) >= 3 {
					switch strings.ToLower(segs[2]) {
					case "views":
						segs[2] = "Views"
					case "genres":
						segs[2] = "Genres"
					case "persons":
						segs[2] = "Persons"
					case "items":
						segs[2] = "Items"
						if len(segs) >= 4 {
							switch strings.ToLower(segs[3]) {
							case "latest":
								segs[3] = "Latest"
							case "resume":
								segs[3] = "Resume"
							}
						}
						if len(segs) >= 5 && strings.EqualFold(segs[4], "playbackinfo") {
							segs[4] = "PlaybackInfo"
						}
					case "favoriteitems":
						segs[2] = "FavoriteItems"
						if len(segs) >= 5 && strings.EqualFold(segs[4], "delete") {
							segs[4] = "Delete"
						}
					case "playeditems":
						segs[2] = "PlayedItems"
						if len(segs) >= 5 && strings.EqualFold(segs[4], "delete") {
							segs[4] = "Delete"
						}
					case "shows":
						segs[2] = "Shows"
						if len(segs) >= 4 && strings.EqualFold(segs[3], "nextup") {
							segs[3] = "NextUp"
						}
					}
				}
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "userviews":
		segs[0] = "UserViews"
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "items":
		segs[0] = "Items"
		if len(segs) == 2 {
			switch strings.ToLower(segs[1]) {
			case "latest":
				segs[1] = "Latest"
			case "resume":
				segs[1] = "Resume"
			}
		} else if len(segs) >= 3 {
			// segs[1] is {ItemId} — preserve exact case!
			switch strings.ToLower(segs[2]) {
			case "playbackinfo":
				segs[2] = "PlaybackInfo"
			case "download":
				segs[2] = "Download"
			case "file":
				segs[2] = "File"
			case "images":
				segs[2] = "Images"
				// segs[3] is {ImageType} — canonicalize common casing cleanly
				if len(segs) >= 4 {
					segs[3] = canonicalImageType(segs[3])
				}
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "genres":
		segs[0] = "Genres"
		// segs[1] (if present) is {name} — preserve exact case!
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "persons":
		segs[0] = "Persons"
		// segs[1] (if present) is {name} — preserve exact case!
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "shows":
		segs[0] = "Shows"
		if len(segs) >= 2 {
			if strings.EqualFold(segs[1], "nextup") {
				segs[1] = "NextUp"
			} else if len(segs) >= 3 {
				switch strings.ToLower(segs[2]) {
				case "seasons":
					segs[2] = "Seasons"
				case "episodes":
					segs[2] = "Episodes"
				}
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "search":
		segs[0] = "Search"
		if len(segs) >= 2 && strings.EqualFold(segs[1], "hints") {
			segs[1] = "Hints"
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "videos":
		segs[0] = "Videos"
		// Supported canonical shapes:
		//   /Videos/{ItemId}/stream[.Container]
		//   /Videos/{ItemId}/original[.Container]
		//   /Videos/{ItemId}/universal
		//   /Videos/{ItemId}/master.m3u8 | main.m3u8 | live.m3u8
		//   /Videos/{ItemId}/{MediaSourceId}/stream[.Container]
		//   /Videos/{ItemId}/{MediaSourceId}/original[.Container]
		//   /Videos/{ItemId}/{MediaSourceId}/Subtitles/{Index}/Stream.{Format}
		//   /Videos/{ItemId}/{MediaSourceId}/Subtitles/{Index}/{StartPositionTicks}/Stream.{Format}
		if len(segs) == 3 {
			segs[2] = canonicalVideoLeaf(segs[2])
		} else if len(segs) == 4 {
			segs[3] = canonicalVideoLeaf(segs[3])
		} else if len(segs) >= 6 && strings.EqualFold(segs[3], "subtitles") {
			segs[3] = "Subtitles"
			if len(segs) == 6 && strings.HasPrefix(strings.ToLower(segs[5]), "stream.") {
				segs[5] = "Stream." + segs[5][len("stream."):]
			} else if len(segs) == 7 && strings.HasPrefix(strings.ToLower(segs[6]), "stream.") {
				segs[6] = "Stream." + segs[6][len("stream."):]
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	case "sessions":
		segs[0] = "Sessions"
		if len(segs) >= 2 {
			switch strings.ToLower(segs[1]) {
			case "playing":
				segs[1] = "Playing"
				if len(segs) >= 3 {
					switch strings.ToLower(segs[2]) {
					case "progress":
						segs[2] = "Progress"
					case "stopped":
						segs[2] = "Stopped"
					}
				}
			case "logout":
				segs[1] = "Logout"
			case "capabilities":
				segs[1] = "Capabilities"
				if len(segs) >= 3 && strings.EqualFold(segs[2], "full") {
					segs[2] = "Full"
				}
			}
		}
		return "/" + strings.Join(segs, "/"), usedEmbyPrefix, true

	default:
		if usedEmbyPrefix {
			return "/" + strings.Join(segs, "/"), true, true
		}
		return rawPath, false, false
	}
}

func canonicalVideoLeaf(raw string) string {
	lower := strings.ToLower(raw)
	switch {
	case lower == "stream":
		return "stream"
	case strings.HasPrefix(lower, "stream."):
		return "stream." + raw[len("stream."):]
	case lower == "original":
		return "original"
	case strings.HasPrefix(lower, "original."):
		return "original." + raw[len("original."):]
	case lower == "universal":
		return "universal"
	case lower == "master.m3u8" || lower == "main.m3u8" || lower == "live.m3u8":
		return lower
	default:
		return raw
	}
}

func canonicalImageType(raw string) string {
	switch strings.ToLower(raw) {
	case "primary":
		return "Primary"
	case "backdrop":
		return "Backdrop"
	case "banner":
		return "Banner"
	case "thumb":
		return "Thumb"
	case "logo":
		return "Logo"
	case "art":
		return "Art"
	case "disc":
		return "Disc"
	case "box":
		return "Box"
	case "chapter":
		return "Chapter"
	default:
		return raw
	}
}

// PathNormalizerMiddleware rewrites incoming Emby request paths to canonical route casing
// and records whether the client used the /emby prefix.
func PathNormalizerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.Path
		canon, usedPrefix, isEmby := NormalizeEmbyPath(rawPath)
		if isEmby {
			prefix := ""
			if usedPrefix {
				prefix = "/emby"
			}
			ctx := context.WithValue(r.Context(), prefixCtxKey{}, prefix)
			ctx = context.WithValue(ctx, origPathCtxKey{}, rawPath)
			r2 := r.Clone(ctx)
			r2.URL.Path = canon
			if r2.URL.RawPath != "" {
				r2.URL.RawPath = ""
			}
			next.ServeHTTP(w, r2)
			return
		}
		next.ServeHTTP(w, r)
	})
}
