package telemetry

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func klv(key string, typ, width byte, data ...[]byte) []byte {
	b := []byte(key)
	b = append(b, typ, width, 0, 0)
	for _, part := range data {
		b = append(b, part...)
	}
	binary.BigEndian.PutUint16(b[6:], uint16((len(b)-8)/int(width)))
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}
func TestPortableTracks(t *testing.T) {
	gps := klv("STRM", 0, 1, klv("SCAL", 'l', 4, uints(10000000, 10000000, 1000, 1000, 100)), klv("GPSF", 'L', 4, uints(3)), klv("GPSU", 'U', 16, []byte("260903141501.125")), klv("GPS5", 'l', 20, uints(570000000, 240000000, 15000, 5600, 601, 570000010, 240000000, 15000, 5600, 601)))
	gyro := klv("STRM", 0, 1, klv("SCAL", 's', 2, []byte{0, 10}), klv("GYRO", 's', 6, []byte{0, 10, 0, 20, 0xff, 0xe2}))
	newer := klv("STRM", 0, 1, klv("SCAL", 'l', 4, uints(10000000, 10000000, 1000, 1000, 100, 1, 1000, 100, 1)), klv("GPS9", 'l', 36, uints(574000000, 247000000, 4000, 900, 100, 1, 1500, 120, 0, 574000000, 247000000, 4000, 900, 100, 1, 2000, 120, 3)))
	path := filepath.Join(t.TempDir(), "action.mp4")
	write := func(kind string, samples ...[]byte) {
		t.Helper()
		if err := os.WriteFile(path, subtitleMP4(kind, samples...), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("gpmd", klv("DEVC", 0, 1, gps, gyro), klv("DEVC", 0, 1, newer))
	ctx := context.Background()
	f, info, e := ExtractMP4(ctx, path)
	if e != nil || len(f) != 4 || info.Protocol != "gopro_gpmf" || f[0].Lat != 57 || f[0].Additional["horizontal_speed_ms"] != 5.6 || f[0].Additional["gyro_3"] != -3.0 || f[1].SampleTime != 500*time.Millisecond || f[2].Available.GPS || f[3].GPSTime.Format(time.RFC3339) != "2000-01-02T00:00:02Z" {
		t.Fatalf("GPMF %v %+v", e, f)
	}
	if _, _, e := ExtractMP4(WithAnalysisLimits(ctx, AnalysisLimits{MaxFrames: 3}), path); !errors.Is(e, ErrAnalysisLimit) {
		t.Fatal(e)
	}
	write("gpmd", []byte("DEVC\x00\x01\xff\xff"))
	if _, _, e := ExtractMP4(ctx, path); e == nil {
		t.Fatal("truncated KLV")
	}
	le := binary.LittleEndian
	pos := []byte{0, 0, 5, 0}
	for _, v := range []float64{56.9, 24.1, 100} {
		pos = le.AppendUint64(pos, math.Float64bits(v))
	}
	write("camm", pos, append([]byte{0, 0, 3, 0}, make([]byte, 12)...), pos)
	f, info, e = ExtractMP4(ctx, path)
	if e != nil || len(f) != 2 || info.Protocol != "camm" || f[1].SampleTime != 2*time.Second || f[0].Lon != 24.1 || f[0].Available.AltASL || f[0].Additional["gps_altitude_m"] != 100.0 {
		t.Fatalf("CAMM %v %+v", e, f)
	}
	write("tx3g", prefixedText("$GNRMC,001031.00,A,4404.13993,N,12118.86023,W,0.146,,100117,,,A*7B"))
	f, info, e = ExtractMP4(ctx, path)
	if e != nil || len(f) != 1 || f[0].Lon >= -121 || info.Protocol != "nmea" || f[0].GPSTime.Year() != 2017 {
		t.Fatalf("NMEA %v %+v", e, f)
	}
	if _, e := ParseSRT(strings.NewReader("1\n00:00:00,000 --> 00:00:01,000\n$GNRMC,001031.00,A,4404.13993,N,12118.86023,W,0.146,,100117,,,A*00")); e == nil {
		t.Fatal("bad checksum")
	}
}

func TestStaticMovieMetadataAndNeutralCaptions(t *testing.T) {
	raw := []byte("+56.9496+024.1052+012.5/")
	details := movieDetails(context.Background(), atom("udta", atom("\xa9xyz", uints(0), raw)))
	if details["location_lon"] != 24.1052 || details["location_alt_m"] != 12.5 {
		t.Fatal(details)
	}
	f, e := ParseSRT(strings.NewReader("1\n00:00:02,000 --> 00:00:03,000\nlat=56.19 lng=24.22 speed_kmh=36 alt_agl_m=45"))
	if e != nil || len(f) != 1 || f[0].AltRelative != 45 || f[0].Additional["horizontal_speed_ms"] != 10.0 || f[0].Available.AltASL {
		t.Fatalf("%+v %v", f, e)
	}
}
