package metadata

import (
	"testing"

	"relay/internal/storage"
)

func TestExtractAndFormatMediaSourceQuality(t *testing.T) {
	cases := []struct {
		name     string
		ms       map[string]any
		wantRes  string
		wantQual string
	}{
		{
			name: "letterboxed 4K Dolby Vision via VideoRangeType",
			ms: map[string]any{
				"Id":        "ms-1",
				"Name":      "Interstellar (2014)",
				"Container": "mkv",
				"Bitrate":   float64(48500000),
				"MediaStreams": []any{
					map[string]any{
						"Type":           "Video",
						"Codec":          "hevc",
						"Width":          float64(3840),
						"Height":         float64(1600),
						"VideoRange":     "HDR",
						"VideoRangeType": "DOVI",
					},
				},
			},
			wantRes:  "4K",
			wantQual: "4K Dolby Vision",
		},
		{
			name: "4K HDR10",
			ms: map[string]any{
				"Id":        "ms-2",
				"Name":      "Interstellar 2160p",
				"Container": "mkv",
				"Bitrate":   float64(28400000),
				"MediaStreams": []any{
					map[string]any{
						"Type":           "Video",
						"Codec":          "hevc",
						"Width":          float64(3840),
						"Height":         float64(2160),
						"VideoRange":     "HDR",
						"VideoRangeType": "HDR10",
					},
				},
			},
			wantRes:  "4K",
			wantQual: "4K HDR10",
		},
		{
			name: "1080P H264 SDR",
			ms: map[string]any{
				"Id":        "ms-3",
				"Name":      "Interstellar 1080p",
				"Container": "mkv",
				"Bitrate":   float64(12000000),
				"MediaStreams": []any{
					map[string]any{
						"Type":       "Video",
						"Codec":      "h264",
						"Width":      float64(1920),
						"Height":     float64(800),
						"VideoRange": "SDR",
					},
				},
			},
			wantRes:  "1080P",
			wantQual: "1080P · H264",
		},
		{
			name: "fallback resolution from source name when MediaStreams omitted",
			ms: map[string]any{
				"Id":        "ms-4",
				"Name":      "Interstellar 4K DV HDR10",
				"Container": "mp4",
			},
			wantRes:  "4K",
			wantQual: "4K Dolby Vision / HDR10",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := extractMediaSource("vi-1", "up-1", "item-1", "raw-1", tc.ms)
			if got := ResolutionLabel(rec.Width, rec.Height); got != tc.wantRes {
				t.Fatalf("ResolutionLabel(%d,%d) = %q, want %q", rec.Width, rec.Height, got, tc.wantRes)
			}
			if got := FormatMediaSourceQuality(*rec); got != tc.wantQual {
				t.Fatalf("FormatMediaSourceQuality = %q, want %q", got, tc.wantQual)
			}
		})
	}

	lbl := FormatMediaSourceDisplayName("UHD", storage.MediaSourceRecord{
		Width:     3840,
		Height:    1600,
		HDRFormat: "Dolby Vision",
		Bitrate:   48500000,
	}, "Quota Full")
	if lbl != "UHD · 4K Dolby Vision · 48.5 Mbps [Quota Full]" {
		t.Fatalf("unexpected display name: %q", lbl)
	}

	lbl8K := FormatMediaSourceDisplayName("Master8K", storage.MediaSourceRecord{
		Width:      7680,
		Height:     4320,
		VideoCodec: "av1",
		HDRFormat:  "HDR10+",
		Bitrate:    96200000,
	}, "")
	if lbl8K != "Master8K · 8K HDR10+ · 96.2 Mbps" {
		t.Fatalf("unexpected 8K display name: %q", lbl8K)
	}
}

func TestExtractMediaSourceDetailedFieldsAndPrecedence(t *testing.T) {
	t.Run("8K AV1 HDR10+ with video bitrate fallback, multiple audio/subtitles, direct play false", func(t *testing.T) {
		ms := map[string]any{
			"Id":                 "ms-8k",
			"Name":               "Planet Earth III",
			"Container":          "MKV",
			"Size":               float64(18_000_000_000),
			"SupportsDirectPlay": false,
			"MediaStreams": []any{
				map[string]any{
					"Type":   "Video",
					"Codec":  "mjpeg",
					"Width":  float64(600),
					"Height": float64(900),
				},
				map[string]any{
					"Type":           "Video",
					"Codec":          "AV01",
					"Width":          float64(7680),
					"Height":         float64(4320),
					"BitRate":        float64(95_000_000),
					"VideoRange":     "HDR",
					"VideoRangeType": "HDR10Plus",
				},
				map[string]any{
					"Type":      "Audio",
					"Codec":     "AAC",
					"IsDefault": false,
				},
				map[string]any{
					"Type":      "Audio",
					"Codec":     "TrueHD",
					"IsDefault": true,
				},
				map[string]any{
					"Type":      "Audio",
					"Codec":     "DTS",
					"IsDefault": false,
				},
				map[string]any{"Type": "Subtitle", "Codec": "subrip"},
				map[string]any{"Type": "Subtitle", "Codec": "ass"},
			},
		}

		rec := extractMediaSource("vi-8k", "up-1", "item-8k", "ms-8k", ms)
		if rec.Width != 7680 || rec.Height != 4320 {
			t.Fatalf("dimensions = %dx%d, want 7680x4320", rec.Width, rec.Height)
		}
		if got := ResolutionLabel(rec.Width, rec.Height); got != "8K" {
			t.Fatalf("ResolutionLabel = %q, want 8K", got)
		}
		if rec.VideoCodec != "av1" {
			t.Fatalf("VideoCodec = %q, want av1", rec.VideoCodec)
		}
		if rec.HDRFormat != "HDR10+" {
			t.Fatalf("HDRFormat = %q, want HDR10+", rec.HDRFormat)
		}
		if rec.Bitrate != 95_000_000 {
			t.Fatalf("Bitrate = %d, want 95000000", rec.Bitrate)
		}
		if rec.AudioCodec != "truehd" {
			t.Fatalf("AudioCodec = %q, want truehd", rec.AudioCodec)
		}
		if rec.AudioTracks != 3 {
			t.Fatalf("AudioTracks = %d, want 3", rec.AudioTracks)
		}
		if rec.SubtitleCount != 2 {
			t.Fatalf("SubtitleCount = %d, want 2", rec.SubtitleCount)
		}
		if rec.SupportsDirectPlay {
			t.Fatalf("SupportsDirectPlay = true, want false")
		}
		if rec.Container != "mkv" {
			t.Fatalf("Container = %q, want mkv", rec.Container)
		}
	})

	t.Run("letterboxed 8K via width >= 7000 and default SupportsDirectPlay true", func(t *testing.T) {
		ms := map[string]any{
			"Id":        "ms-8k-lb",
			"Name":      "Cinema 8K",
			"Container": "mkv",
			"Bitrate":   float64(82_000_000),
			"MediaStreams": []any{
				map[string]any{
					"Type":           "Video",
					"Codec":          "H.265",
					"Width":          float64(7680),
					"Height":         float64(3200),
					"VideoRange":     "HDR",
					"VideoRangeType": "DOVIWithHDR10Plus",
				},
				map[string]any{
					"Type":  "Audio",
					"Codec": "eac3",
				},
			},
		}

		rec := extractMediaSource("vi-8k-lb", "up-1", "item-8k-lb", "ms-8k-lb", ms)
		if got := ResolutionLabel(rec.Width, rec.Height); got != "8K" {
			t.Fatalf("ResolutionLabel(%d,%d) = %q, want 8K", rec.Width, rec.Height, got)
		}
		if rec.VideoCodec != "hevc" {
			t.Fatalf("VideoCodec = %q, want hevc", rec.VideoCodec)
		}
		if rec.HDRFormat != "Dolby Vision / HDR10+" {
			t.Fatalf("HDRFormat = %q, want Dolby Vision / HDR10+", rec.HDRFormat)
		}
		if !rec.SupportsDirectPlay {
			t.Fatalf("SupportsDirectPlay = false, want true when key absent")
		}
		if rec.AudioTracks != 1 || rec.AudioCodec != "eac3" {
			t.Fatalf("audio = (%d, %q), want (1, eac3)", rec.AudioTracks, rec.AudioCodec)
		}
	})

	t.Run("720P H264 SDR with explicit SupportsDirectPlay true", func(t *testing.T) {
		ms := map[string]any{
			"Id":                 "ms-720p",
			"Name":               "Show S01E01",
			"Container":          "mp4",
			"Bitrate":            float64(4_200_000),
			"SupportsDirectPlay": true,
			"MediaStreams": []any{
				map[string]any{
					"Type":       "Video",
					"Codec":      "avc1",
					"Width":      float64(1280),
					"Height":     float64(720),
					"VideoRange": "SDR",
				},
			},
		}

		rec := extractMediaSource("vi-720", "up-1", "item-720", "ms-720p", ms)
		if got := ResolutionLabel(rec.Width, rec.Height); got != "720P" {
			t.Fatalf("ResolutionLabel = %q, want 720P", got)
		}
		if rec.VideoCodec != "h264" {
			t.Fatalf("VideoCodec = %q, want h264", rec.VideoCodec)
		}
		if rec.HDRFormat != "" {
			t.Fatalf("HDRFormat = %q, want empty string for SDR", rec.HDRFormat)
		}
		if !rec.SupportsDirectPlay {
			t.Fatalf("SupportsDirectPlay = false, want true")
		}
	})

	t.Run("real stream fields strictly beat conflicting filename and source-name markers", func(t *testing.T) {
		ms := map[string]any{
			"Id":        "ms-real-wins",
			"Name":      "Dune 2021 8K 4320p REMUX AV1 DV HDR10+.mkv",
			"Path":      "/mnt/8K-DV-REMUX/Dune.2021.2160p.HEVC.DolbyVision.HDR10+.mkv",
			"Container": "mkv",
			"Bitrate":   float64(10_500_000),
			"MediaStreams": []any{
				map[string]any{
					"Type":           "Video",
					"Codec":          "h264",
					"Width":          float64(1920),
					"Height":         float64(1080),
					"VideoRange":     "SDR",
					"VideoRangeType": "SDR",
					"DisplayTitle":   "1080p H264 SDR",
				},
			},
		}

		rec := extractMediaSource("vi-real", "up-1", "item-real", "ms-real-wins", ms)
		if rec.Width != 1920 || rec.Height != 1080 {
			t.Fatalf("dimensions = %dx%d, want 1920x1080 (must not use 8K/4K from filename)", rec.Width, rec.Height)
		}
		if got := ResolutionLabel(rec.Width, rec.Height); got != "1080P" {
			t.Fatalf("ResolutionLabel = %q, want 1080P", got)
		}
		if rec.VideoCodec != "h264" {
			t.Fatalf("VideoCodec = %q, want h264 (must not use AV1/HEVC from filename)", rec.VideoCodec)
		}
		if rec.HDRFormat != "" {
			t.Fatalf("HDRFormat = %q, want empty SDR (must not use DV/HDR10+ from filename)", rec.HDRFormat)
		}
	})

	t.Run("real HDR10 stream is not overridden by DV marker in source name", func(t *testing.T) {
		ms := map[string]any{
			"Id":        "ms-hdr10-wins",
			"Name":      "Blade Runner 2049 4K DV REMUX",
			"Container": "mkv",
			"MediaStreams": []any{
				map[string]any{
					"Type":           "Video",
					"Codec":          "hevc",
					"Width":          float64(3840),
					"Height":         float64(2160),
					"VideoRange":     "HDR",
					"VideoRangeType": "HDR10",
				},
			},
		}

		rec := extractMediaSource("vi-hdr10", "up-1", "item-hdr10", "ms-hdr10-wins", ms)
		if rec.HDRFormat != "HDR10" {
			t.Fatalf("HDRFormat = %q, want HDR10", rec.HDRFormat)
		}
	})

	t.Run("fallback to filename markers only when MediaStreams omitted and ignores parent directory names", func(t *testing.T) {
		ms8K := map[string]any{
			"Id":        "ms-fb-8k",
			"Name":      "Demo.4320p.AV1.HDR10+.REMUX",
			"Container": "mkv",
		}
		rec8K := extractMediaSource("vi-fb-8k", "up-1", "item-fb-8k", "ms-fb-8k", ms8K)
		if rec8K.Height != 4320 || ResolutionLabel(rec8K.Width, rec8K.Height) != "8K" {
			t.Fatalf("fallback 8K = (height=%d, label=%q), want (4320, 8K)", rec8K.Height, ResolutionLabel(rec8K.Width, rec8K.Height))
		}
		if rec8K.VideoCodec != "av1" {
			t.Fatalf("fallback VideoCodec = %q, want av1", rec8K.VideoCodec)
		}
		if rec8K.HDRFormat != "HDR10+" {
			t.Fatalf("fallback HDRFormat = %q, want HDR10+", rec8K.HDRFormat)
		}

		msPath := map[string]any{
			"Id":        "ms-fb-path",
			"Name":      "Sample",
			"Path":      "/media/8K-DV-Movies/Sample.720p.x264.mkv",
			"Container": "mkv",
		}
		recPath := extractMediaSource("vi-fb-path", "up-1", "item-fb-path", "ms-fb-path", msPath)
		if recPath.Height != 720 || ResolutionLabel(recPath.Width, recPath.Height) != "720P" {
			t.Fatalf("path basename fallback = (height=%d, label=%q), want (720, 720P)", recPath.Height, ResolutionLabel(recPath.Width, recPath.Height))
		}
		if recPath.VideoCodec != "h264" {
			t.Fatalf("path basename codec = %q, want h264", recPath.VideoCodec)
		}
		if recPath.HDRFormat != "" {
			t.Fatalf("path basename HDRFormat = %q, want empty (parent dir 8K-DV must be ignored)", recPath.HDRFormat)
		}
	})
}
