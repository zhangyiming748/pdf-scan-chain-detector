// 生成三类测试样本 PDF：native（原生矢量）、once（一次扫描）、reprint（打印后二次扫描）
package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand"
	"os"
	"path/filepath"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

const (
	imgW = 1240 // A4 @150DPI
	imgH = 1754
)

func main() {
	outDir := "testdata/samples"
	if len(os.Args) > 1 {
		outDir = os.Args[1]
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fatal(err)
	}

	if err := genNative(filepath.Join(outDir, "native.pdf")); err != nil {
		fatal(fmt.Errorf("native: %w", err))
	}
	if err := genScan(filepath.Join(outDir, "once.pdf"), false); err != nil {
		fatal(fmt.Errorf("once: %w", err))
	}
	if err := genScan(filepath.Join(outDir, "reprint.pdf"), true); err != nil {
		fatal(fmt.Errorf("reprint: %w", err))
	}
	fmt.Println("samples written to", outDir)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ERROR:", err)
	os.Exit(1)
}

// genNative 手写最小矢量 PDF（文本 + 线条，无位图）
func genNative(path string) error {
	var buf bytes.Buffer
	offs := make([]int, 6) // obj 1..5

	writeObj := func(num int, body string) {
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>")

	stream := "BT /F1 26 Tf 60 770 Td (Quarterly Assessment Report) Tj ET\n" +
		"BT /F1 13 Tf 60 730 Td (This is a native electronic PDF exported from Word.) Tj ET\n" +
		"BT /F1 13 Tf 60 706 Td (Line 2: vector text, sharp edges, no raster noise.) Tj ET\n" +
		"BT /F1 13 Tf 60 682 Td (Line 3: selectable copy text layer present.) Tj ET\n" +
		"0.8 w 60 650 m 535 650 l S\n" +
		"BT /F1 12 Tf 60 620 Td (Signature: ______________  Date: 2026-12-01) Tj ET\n"
	writeObj(4, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	writeObj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// genScan 生成扫描类样本：白底文档页 + 文字条，reprint=true 时叠加半调网点
func genScan(path string, reprint bool) error {
	os.Remove(path) // ImportImagesFile 对已存在文件是追加语义，先清掉旧样本
	rng := rand.New(rand.NewSource(42))
	g := docPage(rng)

	if reprint {
		blur(g, 1)          // 原件墨迹边缘的灰度过渡
		halftone(g, 4.0)    // 打印半调网点（只调制灰度中间带，与真实激光打印一致）
		blur(g, 1)          // 打印后再扫描的采样模糊
		addNoise(g, 3.0, rng)
		compressRange(g, 35, 220) // 打印+重扫造成的动态范围压缩
	} else {
		blur(g, 1) // 扫描采样的柔和边缘
		addNoise(g, 2.5, rng)
		vignette(g) // 扫描光照轻微不均
	}

	tmp, err := os.MkdirTemp("", "pscd-gen-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	pngPath := filepath.Join(tmp, "page.png")
	f, err := os.Create(pngPath)
	if err != nil {
		return err
	}
	if err := png.Encode(f, g); err != nil {
		f.Close()
		return err
	}
	f.Close()

	imp := pdfcpu.DefaultImportConfig()
	imp.Pos = types.Full
	imp.Scale = 1
	imp.PageDim = &types.Dim{Width: 595, Height: 842}
	imp.UserDim = true
	imp.InpUnit = types.POINTS
	return api.ImportImagesFile(context.Background(), []string{pngPath}, path, imp, model.NewDefaultConfiguration())
}

// docPage 画一张“文档”：白底 + 标题条 + 多行文字条
func docPage(rng *rand.Rand) *image.Gray {
	g := image.NewGray(image.Rect(0, 0, imgW, imgH))
	for y := 0; y < imgH; y++ {
		for x := 0; x < imgW; x++ {
			g.SetGray(x, y, color.Gray{Y: 248})
		}
	}
	// 标题
	fillRect(g, 120, 140, 700, 175, 20)
	// 正文行：离散"字符"块阵列（宽高相近，模拟真实字形，避免长横条产生强水平谐波）
	y := 240
	for row := 0; row < 34; row++ {
		rowH := 14 + rng.Intn(5)
		x := 120
		wordLen := 0
		for x < 1080 {
			if wordLen == 0 || wordLen >= 4+rng.Intn(8) { // 词边界
				x += 6 + rng.Intn(6) // 空格
				wordLen = 0
				if x >= 1080 {
					break
				}
			}
			cw := 7 + rng.Intn(9) // 字宽
			ch := rowH - rng.Intn(3)
			fillRect(g, x, y, x+cw, y+ch, 25)
			x += cw + 2 + rng.Intn(2)
			wordLen++
		}
		y += rowH + 22 + rng.Intn(7)
		if row == 16 {
			y += 24 // 段落间距
		}
	}
	// 底部签名线
	fillRect(g, 120, 1620, 520, 1623, 60)
	fillRect(g, 640, 1620, 1040, 1623, 60)
	// 浅灰表格区（中间调底纹：打印后网点占空比高，是网点检测的黄金区域）
	fillRect(g, 120, 1440, 1040, 1600, 170)
	for gx := 120; gx <= 1040; gx += 153 {
		fillRect(g, gx, 1440, gx+2, 1600, 110)
	}
	for gy := 1440; gy <= 1600; gy += 40 {
		fillRect(g, 120, gy, 1040, gy+2, 110)
	}
	return g
}

func fillRect(g *image.Gray, x0, y0, x1, y1 int, v uint8) {
	r := image.Rect(x0, y0, x1, y1)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if x >= 0 && x < g.Bounds().Dx() && y >= 0 && y < g.Bounds().Dy() {
				g.SetGray(x, y, color.Gray{Y: v})
			}
		}
	}
}

// halftone 45° 网点屏幕二值化（模拟激光打印半调）
func halftone(g *image.Gray, period float64) {
	b := g.Bounds()
	out := image.NewGray(b)
	cos45, sin45 := math.Cos(math.Pi/4), math.Sin(math.Pi/4)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			v := float64(g.GrayAt(x, y).Y)
			// 屏幕函数：45° 正弦网格
			t := (float64(x)*cos45 + float64(y)*sin45) / period
			screen := 128 + 95*math.Sin(2*math.Pi*t)
			nv := uint8(0)
			if v >= screen {
				nv = 255
			}
			out.SetGray(x, y, color.Gray{Y: nv})
		}
	}
	copy(g.Pix, out.Pix)
}

// blur 简易盒式模糊 radius 次
func blur(g *image.Gray, rounds int) {
	b := g.Bounds()
	w, h := b.Dx(), b.Dy()
	for r := 0; r < rounds; r++ {
		tmp := make([]uint8, len(g.Pix))
		copy(tmp, g.Pix)
		for y := 1; y < h-1; y++ {
			for x := 1; x < w-1; x++ {
				i := y*w + x
				s := int(tmp[i-1]) + int(tmp[i+1]) + int(tmp[i-w]) + int(tmp[i+w]) + int(tmp[i])
				g.Pix[i] = uint8(s / 5)
			}
		}
	}
}

// addNoise 高斯噪声
func addNoise(g *image.Gray, sigma float64, rng *rand.Rand) {
	for i := range g.Pix {
		n := rng.NormFloat64() * sigma
		v := float64(g.Pix[i]) + n
		if v < 0 {
			v = 0
		}
		if v > 255 {
			v = 255
		}
		g.Pix[i] = uint8(v)
	}
}

// vignette 垂直光照渐变（模拟扫描不均）
func vignette(g *image.Gray) {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	for y := 0; y < h; y++ {
		delta := 6.0 * math.Sin(math.Pi*float64(y)/float64(h))
		for x := 0; x < w; x++ {
			i := y*w + x
			v := float64(g.Pix[i]) - delta
			if v < 0 {
				v = 0
			}
			if v > 255 {
				v = 255
			}
			g.Pix[i] = uint8(v)
		}
	}
}

// compressRange 将 [lo,hi] 线性拉伸到 [0,255]（动态范围压缩的逆向模拟）
func compressRange(g *image.Gray, lo, hi uint8) {
	var lut [256]uint8
	for i := 0; i < 256; i++ {
		v := (float64(i) - float64(lo)) / (float64(hi) - float64(lo)) * 255
		if v < 0 {
			v = 0
		}
		if v > 255 {
			v = 255
		}
		lut[i] = uint8(v)
	}
	for i := range g.Pix {
		g.Pix[i] = lut[g.Pix[i]]
	}
}
