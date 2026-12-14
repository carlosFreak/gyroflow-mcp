package lut

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Blend returns a .cube that applies the LUT at path with the given strength:
// 1 is the LUT as it is, 0 leaves the image unchanged. It mixes every table
// entry with the identity, which for lut3d's linear interpolation gives
// exactly the same result as mixing the image with and without the LUT.
// Amounts of 1 or more return path; the blended file is cached in the
// system temp folder, so a render that starts later still finds it.
func Blend(path string, amount float64) (string, error) {
	if amount >= 1 {
		return path, nil
	}
	if amount < 0 {
		return "", fmt.Errorf("lut_amount must be 0-1, got %g", amount)
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(src) > maxCubeBytes {
		return "", fmt.Errorf("%s is too large", path)
	}
	sum := sha256.Sum256(append(src, strconv.FormatFloat(amount, 'f', 4, 64)...))
	dir := filepath.Join(os.TempDir(), "gyroflow-mcp-luts")
	out := filepath.Join(dir, hex.EncodeToString(sum[:8])+".cube")
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	data, err := blendCube(strings.NewReader(string(src)), amount)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	return out, os.Rename(tmp, out)
}

// blendCube rewrites a 3D .cube with every entry mixed toward the identity.
func blendCube(r io.Reader, k float64) ([]byte, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var header, rows []string
	size := 0
	dmin, dmax := [3]float64{0, 0, 0}, [3]float64{1, 1, 1}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		switch strings.ToUpper(fields[0]) {
		case "LUT_3D_SIZE":
			n, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || n < 2 || n > 256 {
				return nil, fmt.Errorf("LUT_3D_SIZE must be 2-256")
			}
			size = n
			header = append(header, line)
			continue
		case "DOMAIN_MIN", "DOMAIN_MAX":
			if len(fields) == 4 {
				var v [3]float64
				for i := range v {
					v[i], _ = strconv.ParseFloat(fields[i+1], 64)
				}
				if strings.EqualFold(fields[0], "DOMAIN_MIN") {
					dmin = v
				} else {
					dmax = v
				}
			}
			header = append(header, line)
			continue
		case "LUT_3D_INPUT_RANGE":
			if len(fields) == 3 {
				lo, _ := strconv.ParseFloat(fields[1], 64)
				hi, _ := strconv.ParseFloat(fields[2], 64)
				dmin, dmax = [3]float64{lo, lo, lo}, [3]float64{hi, hi, hi}
			}
			header = append(header, line)
			continue
		case "TITLE":
			header = append(header, line)
			continue
		case "LUT_1D_SIZE":
			return nil, fmt.Errorf("only 3D LUTs are supported")
		}
		rows = append(rows, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if size == 0 || len(rows) != size*size*size {
		return nil, fmt.Errorf("table does not match LUT_3D_SIZE")
	}
	var b strings.Builder
	for _, h := range header {
		b.WriteString(h)
		b.WriteByte('\n')
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }
	step := float64(size - 1)
	for i, row := range rows {
		// .cube order: red changes fastest, then green, then blue.
		idx := [3]int{i % size, (i / size) % size, i / (size * size)}
		fields := strings.Fields(row)
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected line %q", row)
		}
		for c := range 3 {
			v, err := strconv.ParseFloat(fields[c], 64)
			if err != nil {
				return nil, fmt.Errorf("unexpected line %q", row)
			}
			id := dmin[c] + float64(idx[c])/step*(dmax[c]-dmin[c])
			if c > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(f(id + k*(v-id)))
		}
		b.WriteByte('\n')
	}
	return []byte(b.String()), nil
}
