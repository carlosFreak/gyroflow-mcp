package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/carlosFreak/gyroflow-mcp/internal/backend"
)

// A LUT render first has gyroflow write a near-lossless intermediate, then
// ffmpeg applies the LUT and encodes the final file once. HEVC 10-bit at
// 400 Mbps is about 3 GB a minute in 4K60, a third of what ProRes takes.
const (
	lutIntermediateCodec   = "H.265/HEVC"
	lutIntermediateBitrate = 400.0 // Mbps
	lutIntermediateSuffix  = "_lutsrc"
	// lutSpaceFactor estimates the disk an intermediate needs from the source
	// size: drone clips are about 100-150 Mbps against the 400 Mbps intermediate.
	lutSpaceFactor = 4
)

// FindFFmpeg returns the ffmpeg binary, or "" when it is not installed. The
// server often runs with a minimal PATH, so Homebrew's folders are tried too.
func FindFFmpeg() string {
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	for _, p := range []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

// LUTBackend applies StabilizeRequest.LUT after the inner backend renders.
// Requests without a LUT pass straight through.
type LUTBackend struct {
	backend.Backend
	ffmpeg string
}

// NewLUT wraps inner. ffmpeg may be "": LUT requests then fail with advice.
func NewLUT(inner backend.Backend, ffmpeg string) *LUTBackend {
	return &LUTBackend{Backend: inner, ffmpeg: ffmpeg}
}

// lutEncoder is how ffmpeg writes the final file for one gyroflow codec.
type lutEncoder struct {
	args []string
	ext  string
}

func encoderFor(codec string, mbps float64) (lutEncoder, error) {
	br := strconv.FormatFloat(mbps, 'f', -1, 64) + "M"
	switch codec {
	case "H.265/HEVC":
		return lutEncoder{[]string{"-c:v", "hevc_videotoolbox", "-profile:v", "main10", "-pix_fmt", "p010le", "-tag:v", "hvc1", "-b:v", br}, ".mp4"}, nil
	case "H.264/AVC":
		return lutEncoder{[]string{"-c:v", "h264_videotoolbox", "-pix_fmt", "yuv420p", "-b:v", br}, ".mp4"}, nil
	case "ProRes":
		return lutEncoder{[]string{"-c:v", "prores_videotoolbox", "-profile:v", "standard"}, ".mov"}, nil
	}
	return lutEncoder{}, fmt.Errorf("a LUT can only be applied with codec H.265/HEVC, H.264/AVC or ProRes, not %q", codec)
}

// finalOutput is the codec and bitrate the user asked for: typed config, then
// raw out_params, then the preset file, then the source's own.
func (b *LUTBackend) finalOutput(ctx context.Context, req backend.StabilizeRequest) (codec string, mbps float64) {
	if req.PresetPath != "" {
		if raw, err := os.ReadFile(req.PresetPath); err == nil {
			var p struct {
				Output struct {
					Codec   string  `json:"codec"`
					Bitrate float64 `json:"bitrate"`
				} `json:"output"`
			}
			if json.Unmarshal(raw, &p) == nil {
				codec, mbps = p.Output.Codec, p.Output.Bitrate
			}
		}
	}
	if v, ok := req.OutParams["codec"].(string); ok && v != "" {
		codec = v
	}
	if v, ok := req.OutParams["bitrate"].(float64); ok && v > 0 {
		mbps = v
	}
	if o := req.Config; o != nil && o.Output != nil {
		if o.Output.Codec != nil {
			codec = *o.Output.Codec
		}
		if o.Output.Bitrate != nil {
			mbps = *o.Output.Bitrate
		}
	}
	if codec == "" || mbps <= 0 {
		srcCodec, srcMbps := b.probeVideo(ctx, req.Inputs[0])
		if codec == "" {
			codec = srcCodec
		}
		if mbps <= 0 {
			mbps = srcMbps
		}
	}
	if codec == "" {
		codec = "H.265/HEVC"
	}
	if mbps <= 0 {
		mbps = 100
	}
	return codec, mbps
}

// probeVideo returns the gyroflow codec name and Mbps of path's video, or zero
// values when ffprobe cannot tell.
func (b *LUTBackend) probeVideo(ctx context.Context, path string) (string, float64) {
	out, err := exec.CommandContext(ctx, b.ffprobe(), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,bit_rate", "-of", "default=nw=1", path).Output()
	if err != nil {
		return "", 0
	}
	var codec string
	var mbps float64
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "codec_name":
			codec = map[string]string{"hevc": "H.265/HEVC", "h264": "H.264/AVC", "prores": "ProRes"}[v]
		case "bit_rate":
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				mbps = math.Round(n / 1e6)
			}
		}
	}
	return codec, mbps
}

func (b *LUTBackend) ffprobe() string {
	return filepath.Join(filepath.Dir(b.ffmpeg), "ffprobe")
}

func (b *LUTBackend) Stabilize(ctx context.Context, req backend.StabilizeRequest, onProgress backend.ProgressFunc) (*backend.Result, error) {
	if req.LUT == "" && req.Color.IsZero() {
		return b.Backend.Stabilize(ctx, req, onProgress)
	}
	if b.ffmpeg == "" {
		return nil, fmt.Errorf("a LUT or color adjustments need ffmpeg: install it with `brew install ffmpeg`, or render without them")
	}
	if err := req.Color.Validate(); err != nil {
		return nil, err
	}
	if len(req.Inputs) == 0 {
		return nil, fmt.Errorf("no inputs")
	}
	codec, mbps := b.finalOutput(ctx, req)
	enc, err := encoderFor(codec, mbps)
	if err != nil {
		return nil, err
	}
	suffix := req.Suffix
	if suffix == "" {
		suffix = "_stabilized"
	}
	destDir, err := requestedOutputFolder(req.OutParams)
	if err != nil {
		return nil, err
	}
	var need int64
	for _, in := range req.Inputs {
		dir := destDir
		if dir == "" {
			dir = filepath.Dir(in)
		}
		final := filepath.Join(dir, stem(filepath.Base(in))+suffix+enc.ext)
		if !req.Overwrite {
			if _, err := os.Lstat(final); err == nil {
				return nil, fmt.Errorf("output already exists: %s (set overwrite or use another suffix)", final)
			}
		}
		if info, err := os.Stat(in); err == nil {
			need += info.Size() * lutSpaceFactor
		}
		if free, ok := freeBytes(dir); ok && uint64(need) > free {
			return nil, fmt.Errorf("not enough space for the LUT intermediate: need about %.1f GB in %s, %.1f GB free", float64(need)/1e9, dir, float64(free)/1e9)
		}
	}

	inter := req
	inter.LUT, inter.Color = "", nil
	inter.Suffix = suffix + lutIntermediateSuffix
	inter.Overwrite = true // its name is ours; the final file was checked above
	cfg := backend.GyroflowConfig{}
	if req.Config != nil {
		cfg = *req.Config
	}
	out := backend.OutputConfig{}
	if cfg.Output != nil {
		out = *cfg.Output
	}
	ic, ib, gpu, none := lutIntermediateCodec, lutIntermediateBitrate, true, ""
	out.Codec, out.Bitrate, out.UseGPU, out.CodecOptions = &ic, &ib, &gpu, &none
	cfg.Output = &out
	inter.Config = &cfg
	inter.OutParams = backend.OutParams{}
	for k, v := range req.OutParams {
		if k != "codec" && k != "bitrate" && k != "codec_options" {
			inter.OutParams[k] = v
		}
	}

	res, err := b.Backend.Stabilize(ctx, inter, onProgress)
	if err != nil {
		if res != nil {
			removeAll(res.OutputPaths)
		}
		return res, err
	}
	finals, err := b.applyGrade(ctx, req.LUT, req.Color, res.OutputPaths, enc, onProgress)
	removeAll(res.OutputPaths)
	res.OutputPaths = finals
	return res, err
}

func removeAll(paths []string) {
	for _, p := range paths {
		os.Remove(p)
	}
}

// gradeGraph is the ffmpeg filter graph for a LUT and color adjustments.
// pre runs before the LUT (denoise), main is the LUT and the RGB color
// operations, post runs last (sharpening). mask, when set, is a vignette
// image read as input 1 and multiplied in between main and post.
type gradeGraph struct {
	pre, main, post []string
	mask            string
}

// segment is the filter_complex text taking label in to label out.
func (g gradeGraph) segment(in, out string) string {
	first := append(append([]string{}, g.pre...), g.main...)
	if g.mask == "" {
		chain := append(first, g.post...)
		if len(chain) == 0 {
			chain = []string{"null"}
		}
		return in + strings.Join(chain, ",") + out
	}
	var b strings.Builder
	b.WriteString(in + strings.Join(append(first, "format=gbrp16le", "split"), ",") + "[gv][gr];")
	b.WriteString("[1:v]format=gbrp16le[gm];[gm][gr]scale=w=rw:h=rh:flags=bicubic,format=gbrp16le[gm2];")
	b.WriteString("[gv][gm2]blend=all_mode=multiply:shortest=1")
	if len(g.post) > 0 {
		b.WriteString("," + strings.Join(g.post, ","))
	}
	b.WriteString(out)
	return b.String()
}

// inputArgs are the extra ffmpeg input arguments the graph needs.
func (g gradeGraph) inputArgs() []string {
	if g.mask == "" {
		return nil
	}
	return []string{"-loop", "1", "-i", g.mask}
}

// buildGrade builds the graph for a LUT and color adjustments. A non-empty
// cube is copied into dir first: ffmpeg's filter syntax reserves ':' '\” and
// '\\', and a plain name keeps the user's file name out of it. The vignette
// mask is written into dir too.
func buildGrade(ctx context.Context, dir, cube string, c *backend.ColorAdjust) (gradeGraph, error) {
	var g gradeGraph
	if !c.IsZero() && c.Denoise != 0 {
		a, bt := 0.04*c.Denoise, 0.08*c.Denoise
		g.pre = append(g.pre, "format=yuv420p10le",
			fmt.Sprintf("atadenoise=0a=%[1]s:0b=%[2]s:1a=%[1]s:1b=%[2]s:2a=%[1]s:2b=%[2]s:s=9", ff(a), ff(bt)))
	}
	if cube != "" {
		safe := filepath.Join(dir, "lut.cube")
		if err := copyFile(ctx, cube, safe); err != nil {
			return g, err
		}
		g.main = append(g.main, "lut3d=file='"+safe+"'")
	}
	g.main = append(g.main, colorFilters(c)...)
	if !c.IsZero() && c.Vignette != 0 {
		g.mask = filepath.Join(dir, "vignette.png")
		if err := writeVignetteMask(g.mask, c.Vignette); err != nil {
			return g, err
		}
	}
	if !c.IsZero() && c.Sharpness != 0 {
		g.post = append(g.post, "format=yuv420p10le", "unsharp=5:5:"+ff(1.5*c.Sharpness))
	}
	return g, nil
}

func ff(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }

// colorFilters turns the RGB part of c into ffmpeg filters that keep high
// precision: ffmpeg's eq filter would drop to 8 bits and band skies.
// Everything runs in 16-bit RGB: warmth, then one color matrix (exposure,
// tint, saturation), the color wheels as a per-channel table, the tone curve
// and vibrance. 16-bit is about a third faster than float and loses nothing
// visible. Denoise, vignette and sharpening are added by buildGrade.
func colorFilters(c *backend.ColorAdjust) []string {
	if c.IsZero() {
		return nil
	}
	var out []string
	if c.Exposure != 0 || c.Warmth != 0 || c.Saturation != 0 || c.Tint != 0 || c.HasWheels() || c.HasCurve() || c.Vibrance != 0 {
		out = append(out, "format=gbrp16le")
	}
	if c.Warmth != 0 {
		// 6500 K is neutral; lower is warmer. pl=1 keeps the brightness.
		out = append(out, "colortemperature=temperature="+ff(6500-2500*c.Warmth)+":pl=1")
	}
	if c.Exposure != 0 || c.Saturation != 0 || c.Tint != 0 {
		m := ColorMatrix(c)
		out = append(out, fmt.Sprintf("colorchannelmixer=rr=%s:rg=%s:rb=%s:gr=%s:gg=%s:gb=%s:br=%s:bg=%s:bb=%s",
			ff(m[0][0]), ff(m[0][1]), ff(m[0][2]), ff(m[1][0]), ff(m[1][1]), ff(m[1][2]), ff(m[2][0]), ff(m[2][1]), ff(m[2][2])))
	}
	if c.HasWheels() {
		w := func(l, gm, g, o float64) string {
			// lift, then gain, then gamma (2^-gamma), then offset. 65535, not
			// maxval: lutrgb's maxval is 65280 for 16-bit planar formats.
			return fmt.Sprintf("'clip(pow(clip((val/65535+%s*(1-val/65535))*%s,0,1),%s)+%s,0,1)*65535+0.5'",
				ff(l), ff(1+g), strconv.FormatFloat(math.Pow(2, -gm), 'f', 6, 64), ff(o))
		}
		// Packed rgb48le: there lutrgb clips at 65535 (gbrp16le stops at 65280).
		out = append(out, "format=rgb48le", "lutrgb=r="+w(c.LiftR, c.GammaR, c.GainR, c.OffsetR)+
			":g="+w(c.LiftG, c.GammaG, c.GainG, c.OffsetG)+
			":b="+w(c.LiftB, c.GammaB, c.GainB, c.OffsetB), "format=gbrp16le")
	}
	if c.HasCurve() {
		var pts []string
		for _, p := range CurvePoints(c) {
			pts = append(pts, ff(p[0])+"/"+ff(p[1]))
		}
		out = append(out, "curves=all='"+strings.Join(pts, " ")+"'")
	}
	if c.Vibrance != 0 {
		out = append(out, "vibrance=intensity="+ff(c.Vibrance))
	}
	return out
}

// ColorMatrix is the 3x3 matrix for exposure (gain in stops), tint and
// saturation: gain · saturation · tint, applied to a column (r, g, b).
// Rec.709 luma weights keep the brightness for saturation and tint.
func ColorMatrix(c *backend.ColorAdjust) [3][3]float64 {
	g, s := math.Pow(2, c.Exposure), 1+c.Saturation
	lr, lg, lb := 0.2126*(1-s), 0.7152*(1-s), 0.0722*(1-s)
	S := [3][3]float64{{lr + s, lg, lb}, {lr, lg + s, lb}, {lr, lg, lb + s}}
	// tint scales green against red and blue with the luma unchanged.
	tg := 1 - 0.1*c.Tint
	trb := (1 - 0.7152*tg) / 0.2848
	T := [3]float64{trb, tg, trb}
	var m [3][3]float64
	for i := range 3 {
		for j := range 3 {
			m[i][j] = g * S[i][j] * T[j]
		}
	}
	return m
}

// CurvePoints are the tone curve's knots. With contrast alone the curve is
// the same S as before luminance and the others existed (0.5 lies on it).
func CurvePoints(c *backend.ColorAdjust) [][2]float64 {
	k := 0.1 * c.Contrast
	p0 := [2]float64{0, 0}
	if c.Blacks >= 0 {
		p0[1] = 0.1 * c.Blacks
	} else {
		p0[0] = -0.1 * c.Blacks
	}
	p4 := [2]float64{1, 1}
	if c.Whites >= 0 {
		p4[0] = 1 - 0.1*c.Whites
	} else {
		p4[1] = 1 + 0.1*c.Whites
	}
	return [][2]float64{
		p0,
		{0.25, 0.25 - k + 0.1*c.Shadows + 0.05*c.Luminance},
		{0.5, 0.5 + 0.1*c.Luminance},
		{0.75, 0.75 + k + 0.1*c.Highlights + 0.05*c.Luminance},
		p4,
	}
}

// VignetteAt is the vignette mask at normalized frame position (u, v), both
// -1 to 1 from the center: 1 in the middle, 1-amount in the corners.
func VignetteAt(u, v, amount float64) float64 {
	d := math.Sqrt((u*u + v*v) / 2)
	t := math.Min(math.Max((d-0.3)/0.7, 0), 1)
	return 1 - amount*t*t*(3-2*t)
}

// vignetteSize is the mask's side; ffmpeg stretches it to the frame.
const vignetteSize = 1024

func writeVignetteMask(path string, amount float64) error {
	img := image.NewGray16(image.Rect(0, 0, vignetteSize, vignetteSize))
	for y := range vignetteSize {
		v := (float64(y)+0.5)/vignetteSize*2 - 1
		for x := range vignetteSize {
			u := (float64(x)+0.5)/vignetteSize*2 - 1
			img.SetGray16(x, y, color.Gray16{Y: uint16(math.Round(VignetteAt(u, v, amount) * 65535))})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// applyGrade writes one final file per intermediate, reporting stage "lut"
// (or "color" when only color adjustments apply).
func (b *LUTBackend) applyGrade(ctx context.Context, cube string, color *backend.ColorAdjust, inters []string, enc lutEncoder, onProgress backend.ProgressFunc) ([]string, error) {
	tmp, err := os.MkdirTemp("", "gyroflow-lut-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	graph, err := buildGrade(ctx, tmp, cube, color)
	if err != nil {
		return nil, err
	}
	stage := "lut"
	if cube == "" {
		stage = "color"
	}

	files := make([]backend.FileProgress, len(inters))
	for i, p := range inters {
		files[i] = backend.FileProgress{Name: finalName(p, enc.ext), Total: b.frameCount(ctx, p), State: backend.FilePending}
	}
	report := func() {
		if onProgress == nil {
			return
		}
		p := backend.Progress{Stage: stage, Files: append([]backend.FileProgress(nil), files...)}
		for _, f := range files {
			p.Frame += f.Frame
			p.Total += f.Total
		}
		if p.Total > 0 {
			p.Percent = float64(p.Frame) / float64(p.Total) * 100
		}
		onProgress(p)
	}

	var finals []string
	for i, inter := range inters {
		final := filepath.Join(filepath.Dir(inter), files[i].Name)
		partial := strings.TrimSuffix(final, enc.ext) + ".partial" + enc.ext
		files[i].State = backend.FileRendering
		report()
		// Hardware decoding frees the CPU for the filters; ffmpeg falls back
		// to software when it is unavailable.
		args := append([]string{"-v", "error", "-nostats", "-progress", "pipe:1", "-y", "-hwaccel", "videotoolbox", "-i", inter}, graph.inputArgs()...)
		args = append(args, "-filter_complex", graph.segment("[0:v:0]", "[vout]"),
			"-map", "[vout]", "-map", "0:a?", "-map_metadata", "0")
		args = append(args, enc.args...)
		args = append(args, "-c:a", "copy", partial)
		cmd := exec.CommandContext(ctx, b.ffmpeg, args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return finals, err
		}
		var stderr tailBuffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			return finals, err
		}
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "frame="); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					files[i].Frame = min(n, files[i].Total)
					if files[i].Total > 0 {
						files[i].Percent = float64(files[i].Frame) / float64(files[i].Total) * 100
					}
					report()
				}
			}
		}
		if err := cmd.Wait(); err != nil {
			os.Remove(partial)
			return finals, fmt.Errorf("applying the LUT/color to %s failed: %v: %s", final, err, tail(stderr.String(), 500))
		}
		if err := os.Rename(partial, final); err != nil {
			os.Remove(partial)
			return finals, err
		}
		files[i].State, files[i].Frame, files[i].Percent = backend.FileDone, files[i].Total, 100
		report()
		finals = append(finals, final)
	}
	return finals, nil
}

// finalName drops the intermediate marker: clip_stabilized_lutsrc.mp4 →
// clip_stabilized.mp4 (or .mov for ProRes).
func finalName(inter, ext string) string {
	base := stem(filepath.Base(inter))
	return strings.TrimSuffix(base, lutIntermediateSuffix) + ext
}

// frameCount is the video frame count of path, 0 when unknown.
func (b *LUTBackend) frameCount(ctx context.Context, path string) int {
	out, err := exec.CommandContext(ctx, b.ffprobe(), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=nb_frames", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// Preview writes a before/after JPEG of one source frame at second at, with
// the LUT and color applied to the right half, to out. The
// frame is the unstabilized source: it shows color, not framing.
func (b *LUTBackend) Preview(ctx context.Context, input string, at float64, cube string, color *backend.ColorAdjust, out string) error {
	if b.ffmpeg == "" {
		return fmt.Errorf("previews need ffmpeg: install it with `brew install ffmpeg`")
	}
	if err := color.Validate(); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "gyroflow-preview-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	g, err := buildGrade(ctx, tmp, cube, color)
	if err != nil {
		return err
	}
	graph := "[0:v]scale=960:-2,format=yuv420p10le,split[a][b];" + g.segment("[b]", "[g0]") +
		";[g0]format=yuv420p[g];[a]format=yuv420p[o];[o][g]hstack"
	args := append([]string{"-v", "error", "-y", "-ss", strconv.FormatFloat(at, 'f', 2, 64), "-i", input}, g.inputArgs()...)
	args = append(args, "-frames:v", "1", "-filter_complex", graph, "-q:v", "3", out)
	cmd := exec.CommandContext(ctx, b.ffmpeg, args...)
	if o, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("preview failed: %v: %s", err, tail(string(o), 500))
	}
	return nil
}
