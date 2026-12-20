package telemetry

import (
	"context"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var videoCodecs = map[string]string{
	"avc1": "h264", "avc3": "h264", "hvc1": "h265", "hev1": "h265", "dvh1": "dolby_vision", "dvhe": "dolby_vision",
	"av01": "av1", "vp09": "vp9", "mp4v": "mpeg4", "jpeg": "mjpeg", "mjpa": "mjpeg",
	"apch": "prores", "apcn": "prores", "apcs": "prores", "apco": "prores", "ap4h": "prores", "ap4x": "prores",
}
var isoPoint = regexp.MustCompile(`^([+-]\d{2}(?:\.\d+)?)([+-]\d{3}(?:\.\d+)?)([+-]\d+(?:\.\d+)?)?/?$`)

// Camera and static location tags describe the file. They never enter timed telemetry.
func movieDetails(ctx context.Context, moov []byte) map[string]any {
	result := map[string]any{}
	fields := map[string]string{"©mak": "make", "©mod": "model", "©swr": "software", "©day": "recorded", "©xyz": "location", "©too": "encoder", "make": "make", "model": "model", "software": "software", "creationdate": "recorded", "location.ISO6709": "location", "camera.lens_model": "lens"}
	put := func(key string, b []byte) {
		if len(b) == 0 || len(b) > 256 || !utf8.Valid(b) {
			return
		}
		v := strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
		if v == "" || strings.ContainsAny(v, "\x00\r\n") {
			return
		}
		name := fields[strings.TrimPrefix(key, "com.apple.quicktime.")]
		if name == "location" {
			if m := isoPoint.FindStringSubmatch(v); m != nil {
				lat, _ := strconv.ParseFloat(m[1], 64)
				lon, _ := strconv.ParseFloat(m[2], 64)
				if ValidGPS(lat, lon) {
					result["location_lat"] = lat
					result["location_lon"] = lon
					if m[3] != "" {
						alt, _ := strconv.ParseFloat(m[3], 64)
						if finite(alt) {
							result["location_alt_m"] = alt
						}
					}
				}
			}
		} else if name != "" {
			result[name] = v
		}
	}
	udta, _ := childBox(ctx, moov, "udta")
	items, _ := mp4Boxes(ctx, udta)
	for _, it := range items {
		if it.kind[0] == 0xa9 && len(it.data) > 4 {
			put("©"+it.kind[1:], it.data[4:])
		}
	}
	for _, parent := range [][]byte{moov, udta} {
		meta, _ := childBox(ctx, parent, "meta")
		if len(meta) < 8 {
			continue
		}
		if binary.BigEndian.Uint32(meta) == 0 {
			meta = meta[4:]
		}
		keys, _ := childBox(ctx, meta, "keys")
		var names []mp4Box
		if len(keys) >= 8 {
			names, _ = mp4Boxes(ctx, keys[8:])
		}
		list, _ := childBox(ctx, meta, "ilst")
		tags, _ := mp4Boxes(ctx, list)
		for _, tag := range tags {
			key := tag.kind
			i := binary.BigEndian.Uint32([]byte(key))
			if i > 0 && uint64(i) <= uint64(len(names)) && len(names[i-1].data) < 128 {
				key = string(names[i-1].data)
			} else if key[0] == 0xa9 {
				key = "©" + key[1:]
			}
			data, _ := childBox(ctx, tag.data, "data")
			if len(data) > 8 {
				put(key, data[8:])
			}
		}
	}
	return result
}
