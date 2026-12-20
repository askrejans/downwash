package telemetry

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// GPMF uses big-endian, four-byte padded KLV records. Scaling applies only
// to the following values in the same stream. Never infer sensor axis order.
type gpmfRecord struct {
	key   string
	typ   byte
	width int
	data  []byte
}

func gpmfWalk(ctx context.Context, b []byte, visit func(gpmfRecord) error) error {
	for len(b) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(b) < 8 {
			return fmt.Errorf("truncated GPMF header")
		}
		if binary.BigEndian.Uint32(b) == 0 {
			return nil
		}
		width := int(b[5])
		size := width * int(binary.BigEndian.Uint16(b[6:]))
		padded := (size + 3) &^ 3
		if width == 0 || padded > len(b)-8 {
			return fmt.Errorf("invalid GPMF payload")
		}
		if err := visit(gpmfRecord{string(b[:4]), b[4], width, b[8 : 8+size]}); err != nil {
			return err
		}
		b = b[8+padded:]
	}
	return nil
}
func (r gpmfRecord) numbers(row int) []float64 {
	if r.width == 0 || row >= len(r.data)/r.width {
		return nil
	}
	b := r.data[row*r.width : (row+1)*r.width]
	var v []float64
	for len(b) > 0 {
		var n float64
		bo := binary.BigEndian
		switch {
		case r.typ == 'B':
			n = float64(b[0])
			b = b[1:]
		case r.typ == 'b':
			n = float64(int8(b[0]))
			b = b[1:]
		case (r.typ == 's' || r.typ == 'S') && len(b) >= 2:
			x := bo.Uint16(b)
			n = float64(x)
			if r.typ == 's' {
				n = float64(int16(x))
			}
			b = b[2:]
		case (r.typ == 'l' || r.typ == 'L' || r.typ == 'f') && len(b) >= 4:
			x := bo.Uint32(b)
			n = float64(x)
			if r.typ == 'l' {
				n = float64(int32(x))
			} else if r.typ == 'f' {
				n = float64(math.Float32frombits(x))
			}
			b = b[4:]
		default:
			return nil
		}
		if !finite(n) {
			return nil
		}
		v = append(v, n)
	}
	return v
}
func finite(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }

func gpmf(ctx context.Context, b []byte, start, duration time.Duration, frames []Frame) ([]Frame, error) {
	var gps gpmfRecord
	var scale []float64
	var utc time.Time
	var fix, dop float64
	extra := map[string]any{}
	err := gpmfWalk(ctx, b, func(dev gpmfRecord) error {
		if dev.key != "DEVC" {
			return nil
		}
		return gpmfWalk(ctx, dev.data, func(stream gpmfRecord) error {
			if stream.key == "DVNM" && len(stream.data) <= 96 {
				extra["model"] = strings.TrimRight(string(stream.data), "\x00")
			}
			if stream.key != "STRM" {
				return nil
			}
			var factors []float64
			var stamp time.Time
			quality, precision := -1.0, -1.0
			return gpmfWalk(ctx, stream.data, func(r gpmfRecord) error {
				switch r.key {
				case "SCAL":
					factors = nil
					if len(r.data) > 128 {
						return nil
					}
					for i := 0; i < len(r.data)/r.width; i++ {
						factors = append(factors, r.numbers(i)...)
					}
				case "GPSF":
					if v := r.numbers(0); len(v) > 0 {
						quality = v[0]
					}
				case "GPSP":
					if v := r.numbers(0); len(v) > 0 {
						precision = v[0] / 100
					}
				case "GPSU":
					if len(r.data) == 16 {
						stamp, _ = time.Parse("060102150405.000", string(r.data))
					}
				case "GPS5", "GPS9":
					if gps.key == "" || r.key == "GPS9" {
						gps, scale, utc, fix, dop = r, factors, stamp, quality, precision
					}
				case "ACCL", "GYRO", "MAGN", "GRAV", "SHUT", "ISOE", "TMPC", "CORI", "IORI":
					// Retain the first sensor reading of the packet, with the original rate count.
					name := strings.ToLower(r.key)
					if v := r.numbers(0); len(v) > 0 && len(v) <= 4 {
						for j, x := range v {
							if len(factors) > 0 {
								s := factors[j%len(factors)]
								if s == 0 {
									continue
								}
								x /= s
							}
							if !finite(x) {
								continue
							}
							key := name
							if len(v) > 1 {
								key += fmt.Sprintf("_%d", j+1)
							}
							extra[key] = x
						}
						extra[name+"_count"] = len(r.data) / r.width
					}
				}
				return nil
			})
		})
	})
	if err != nil {
		return nil, err
	}
	if gps.key == "" && len(extra) == 0 {
		return frames, nil
	}
	count := 1
	if gps.key != "" {
		cols := 5
		if gps.key == "GPS9" {
			cols = 9
		}
		if gps.typ != 'l' || gps.width != cols*4 || len(scale) != cols {
			return nil, fmt.Errorf("invalid %s scale or record", gps.key)
		}
		for _, s := range scale {
			if s <= 0 {
				return nil, fmt.Errorf("invalid GPS scale")
			}
		}
		count = len(gps.data) / gps.width
	}
	if err := CheckFrameCount(ctx, len(frames)+count); err != nil {
		return nil, err
	}
	if len(frames)+count > 2_000_000 {
		return nil, ErrAnalysisLimit
	}
	for i := 0; i < count; i++ {
		f := Frame{SampleTime: start + time.Duration(float64(duration)*float64(i)/float64(count)), Available: &Availability{}, Additional: map[string]any{}}
		if i == 0 {
			for k, v := range extra {
				f.Additional[k] = v
			}
		}
		if gps.key != "" {
			v := gps.numbers(i)
			for j := range v {
				v[j] /= scale[j]
			}
			if gps.key == "GPS9" {
				dop, fix = v[7], v[8]
				if v[5] >= 0 && v[5] < 36525 && v[6] >= 0 && v[6] < 86400 {
					f.GPSTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(v[5])).Add(time.Duration(v[6] * 1e9))
				}
			} else if i == 0 {
				f.GPSTime = utc
			}
			f.Additional["gps_record"] = gps.key
			if fix >= 0 {
				f.Additional["gps_fix"] = fix
			}
			if dop >= 0 {
				f.Additional["gps_dop"] = dop
			}
			if (fix == 2 || fix == 3 || fix < 0) && ValidGPS(v[0], v[1]) {
				f.Lat, f.Lon, f.Available.GPS = v[0], v[1], true
				if fix != 2 {
					f.AltAbsolute, f.Available.AltASL = v[2], true
				}
				if v[3] >= 0 {
					f.Additional["horizontal_speed_ms"] = v[3]
				}
				if v[4] >= 0 {
					f.Additional["speed_3d_ms"] = v[4]
				}
			}
		}
		frames = append(frames, f)
	}
	return frames, nil
}

// CAMM packets are multiplexed. Keep GPS on its original timestamp and
// attach the latest motion readings with their independent timestamps.
func cammFrame(data []byte, stamp time.Duration, sensors map[string]any) (Frame, bool, error) {
	le := binary.LittleEndian
	f := Frame{Available: &Availability{}, SampleTime: stamp, Additional: map[string]any{}}
	if len(data) < 4 {
		return f, false, fmt.Errorf("short CAMM header")
	}
	kind := le.Uint16(data[2:])
	b := data[4:]
	lengths := []int{12, 8, 12, 12, 12, 24, 56, 12}
	if int(kind) >= len(lengths) {
		return f, false, nil
	}
	if len(b) != lengths[kind] {
		return f, false, fmt.Errorf("invalid CAMM type %d length", kind)
	}
	f32 := func(i int) float64 { return float64(math.Float32frombits(le.Uint32(b[i:]))) }
	f64 := func(i int) float64 { return math.Float64frombits(le.Uint64(b[i:])) }
	if kind != 5 && kind != 6 {
		key := []string{"angle_axis_rad", "exposure", "gyro_rad_s", "accel_m_s2", "position", "", "", "magnetic_ut"}[kind]
		if kind == 1 {
			sensors["exposure_ns"] = le.Uint32(b)
			sensors["readout_ns"] = le.Uint32(b[4:])
		} else {
			for i, axis := range []string{"_x", "_y", "_z"} {
				if n := f32(i * 4); finite(n) {
					sensors[key+axis] = n
				}
			}
		}
		sensors[key+"_time_s"] = stamp.Seconds()
		return f, false, nil
	}
	for k, v := range sensors {
		f.Additional[k] = v
		delete(sensors, k)
	}
	lat, lon, alt := f64(0), f64(8), f64(16)
	valid := true
	if kind == 6 {
		fix := le.Uint32(b[8:])
		valid = fix == 2 || fix == 3
		f.Additional["gps_fix"] = fix
		if t := f64(0); finite(t) {
			f.Additional["gps_epoch_s"] = t
		}
		lat, lon, alt = f64(12), f64(20), f32(28)
		if fix == 3 && finite(alt) {
			f.Additional["ellipsoid_height_m"] = alt
		}
		if valid {
			for i, key := range []string{"horizontal_accuracy_m", "vertical_accuracy_m", "velocity_east_ms", "velocity_north_ms", "vertical_speed_ms", "speed_accuracy_ms"} {
				if n := f32(32 + i*4); finite(n) {
					f.Additional[key] = n
				}
			}
			if speed := math.Hypot(f32(40), f32(44)); finite(speed) {
				f.Additional["horizontal_speed_ms"] = speed
			}
		}
	} else if finite(alt) {
		f.Additional["gps_altitude_m"] = alt
	}
	if valid && ValidGPS(lat, lon) {
		f.Lat, f.Lon, f.Available.GPS = lat, lon, true
	}
	return f, true, nil
}

func nmea(text string, stamp time.Duration) (Frame, bool) {
	for _, s := range strings.Fields(text) {
		if len(s) < 12 || len(s) > 150 || s[0] != '$' || s[len(s)-3] != '*' {
			continue
		}
		body := s[1 : len(s)-3]
		crc, e := strconv.ParseUint(s[len(s)-2:], 16, 8)
		for i := 0; i < len(body); i++ {
			crc ^= uint64(body[i])
		}
		a := strings.Split(body, ",")
		if e != nil || crc != 0 || len(a) < 10 || len(a[0]) != 5 {
			continue
		}
		kind := a[0][2:]
		f := Frame{SampleTime: stamp, Available: &Availability{}, Additional: map[string]any{"nmea": kind}}
		pos := 3
		if kind == "RMC" {
			if a[2] != "A" {
				return f, true
			}
			if speed, e := strconv.ParseFloat(a[7], 64); e == nil && speed >= 0 && finite(speed) {
				f.Additional["horizontal_speed_ms"] = speed * 1852 / 3600
			}
			if course, e := strconv.ParseFloat(a[8], 64); e == nil && course >= 0 && course <= 360 {
				f.Additional["course_deg"] = course
			}
			f.GPSTime, _ = time.Parse("020106150405", a[9]+a[1])
		} else if kind == "GGA" && len(a) > 10 {
			pos = 2
			quality, e := strconv.Atoi(a[6])
			if e != nil || quality < 1 || quality > 5 {
				return f, true
			}
			f.Additional["gps_quality"] = quality
			if alt, e := strconv.ParseFloat(a[9], 64); e == nil && finite(alt) && a[10] == "M" {
				f.AltAbsolute, f.Available.AltASL = alt, true
			}
			if n, e := strconv.Atoi(a[7]); e == nil && n > 0 {
				f.Additional["satellites"] = n
			}
		} else {
			continue
		}
		coord := func(raw, hem, positive, negative string) float64 {
			v, e := strconv.ParseFloat(raw, 64)
			deg, mins := math.Floor(v/100), math.Mod(v, 100)
			if e != nil || v < 0 || mins >= 60 || (hem != positive && hem != negative) {
				return math.NaN()
			}
			x := deg + mins/60
			if hem == negative {
				return -x
			}
			return x
		}
		lat, lon := coord(a[pos], a[pos+1], "N", "S"), coord(a[pos+2], a[pos+3], "E", "W")
		if ValidGPS(lat, lon) {
			f.Lat, f.Lon, f.Available.GPS = lat, lon, true
		}
		return f, true
	}
	return Frame{}, false
}
