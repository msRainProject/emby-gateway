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
}
