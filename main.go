// pdf-scan-chain-detector：区分【原生电子PDF】【原件一次扫描】【打印后二次扫描】
// 用法: Report.exe -dir <PATH> [-threshold 1] [-min-conf 0.7] [-report Report.html] [-json out.json]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"math/cmplx"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	pdf "rsc.io/pdf"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// ---- 输出结构（README §七）----

type PageResult struct {
	PageNo     int      `json:"page_no"`
	PageType   string   `json:"page_type"` // native-vector / scanned-once / scanned-reprint
	Confidence float64  `json:"confidence"`
	Notes      []string `json:"feature_notes"`
	Result     string   `json:"result"`
}

type FileResult struct {
	Path       string       `json:"path"`
	Verdict    string       `json:"verdict"` // native-vector / scanned-once / scanned-reprint / mixed / error
	Confidence float64      `json:"confidence"`
	Pages      []PageResult `json:"pages"`
	Err        string       `json:"error,omitempty"`
}

const (
	TypeNative  = "native-vector"
	TypeOnce    = "scanned-once"
	TypeReprint = "scanned-reprint"
	TypeMixed   = "mixed"
	TypeError   = "error"
)

func main() {
	dir := flag.String("dir", "", "要扫描的根目录（含子目录）")
	jsonOut := flag.String("json", "", "可选：将完整结果导出为 JSON 文件")
	workers := flag.Int("workers", 4, "并发分析数")
	threshold := flag.Int("threshold", 1, "触发生成报告的可疑文件数阈值")
	minConf := flag.Float64("min-conf", 0.7, "可疑文件的最低置信度")
	reportOut := flag.String("report", "Report.html", "报告输出路径（HTML）")
	flag.Parse()

	if *dir == "" {
		flag.Usage()
		os.Exit(2)
	}
	info, err := os.Stat(*dir)
	if err != nil || !info.IsDir() {
		fatal("目录不存在: %s", *dir)
	}

	pdfs, err := collectPDFs(*dir)
	if err != nil {
		fatal("遍历目录失败: %v", err)
	}
	if len(pdfs) == 0 {
		fmt.Printf("目录 %s 下没有找到任何 PDF 文件\n", *dir)
		return
	}
	fmt.Printf("发现 %d 个 PDF（含子目录），开始分析...\n\n", len(pdfs))

	start := time.Now()
	results := analyzeAll(pdfs, *workers)
	elapsed := time.Since(start)

	printReport(results, elapsed)

	if *jsonOut != "" {
		data, err := json.MarshalIndent(results, "", "  ")
		if err == nil {
			if err := os.WriteFile(*jsonOut, data, 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "写 JSON 失败: %v\n", err)
			} else {
				fmt.Printf("\nJSON 报告已写入: %s\n", *jsonOut)
			}
		}
	}

	// 可疑文件（二次打印）筛选与阈值判定
	susp := collectSuspicious(results, *minConf)
	fmt.Printf("\n可疑文件（扫描→打印→二次扫描，置信度 ≥ %.2f）: %d 个\n", *minConf, len(susp))
	for i, s := range susp {
		fmt.Printf("  %d. %s\n     可疑页 %v，最高置信度 %.2f\n", i+1, s.Path, s.SuspPages, s.MaxConf)
	}
	if len(susp) >= *threshold {
		if err := writeHTMLReport(*reportOut, *dir, *threshold, *minConf, susp, results, elapsed); err != nil {
			fmt.Fprintf(os.Stderr, "生成报告失败: %v\n", err)
		} else {
			fmt.Printf("\n达到阈值（%d/%d），报告已生成: %s\n", len(susp), *threshold, *reportOut)
		}
	} else {
		fmt.Printf("\n未达到阈值（%d < %d），不生成报告\n", len(susp), *threshold)
	}
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "错误: "+format+"\n", a...)
	os.Exit(1)
}

// ---- 目录遍历 ----

func collectPDFs(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 无权限子目录跳过
		}
		if d.IsDir() {
			return nil
		}
		if strings.EqualFold(filepath.Ext(p), ".pdf") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// ---- 并发分析 ----

func analyzeAll(pdfs []string, workers int) []FileResult {
	if workers < 1 {
		workers = 1
	}
	if workers > len(pdfs) {
		workers = len(pdfs)
	}
	results := make([]FileResult, len(pdfs))
	var wg sync.WaitGroup
	ch := make(chan int)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range ch {
				results[idx] = analyzeFile(pdfs[idx])
			}
		}()
	}
	for i := range pdfs {
		ch <- i
	}
	close(ch)
	wg.Wait()
	return results
}

// ---- 单文件分析 ----

func analyzeFile(path string) (fr FileResult) {
	fr.Path = path
	defer func() {
		if r := recover(); r != nil {
			fr.Verdict = TypeError
			fr.Err = fmt.Sprintf("panic: %v", r)
		}
	}()

	ctx := context.Background()
	dims, err := api.PageDimsFile(ctx, path)
	if err != nil {
		fr.Verdict = TypeError
		fr.Err = "解析页面尺寸失败: " + err.Error()
		return
	}

	r, err := pdf.Open(path)
	if err != nil {
		fr.Verdict = TypeError
		fr.Err = "打开 PDF 失败: " + err.Error()
		return
	}
	nPage := len(dims)
	if r.NumPage() < nPage {
		nPage = r.NumPage()
	}

	imgByPage, cleanup := extractImages(ctx, path)
	defer cleanup()

	for i := 1; i <= nPage; i++ {
		imgs := imgByPage[i]
		if len(imgs) == 0 && i == 1 && len(imgByPage[0]) > 0 {
			imgs = imgByPage[0] // 页码解析失败的兜底
		}
		pr := analyzePage(r, dims[i-1], i, imgs)
		fr.Pages = append(fr.Pages, pr)
	}

	fr.Verdict, fr.Confidence = fileVerdict(fr.Pages)
	return
}

// extractImages 用 pdfcpu 提取内嵌图像，返回 页码 -> 图像文件列表（0 = 页码未知）与清理函数
func extractImages(ctx context.Context, path string) (map[int][]string, func()) {
	out := map[int][]string{}
	noop := func() {}
	tmp, err := os.MkdirTemp("", "pscd-*")
	if err != nil {
		return out, noop
	}
	cleanup := func() { os.RemoveAll(tmp) }

	conf := model.NewDefaultConfiguration()
	if err := api.ExtractImagesFile(ctx, path, tmp, nil, conf); err != nil {
		fmt.Fprintf(os.Stderr, "[extract] %s: %v\n", filepath.Base(path), err)
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		return out, cleanup
	}
	// 命名格式: <pdf名>_<页码>_<图像名>.<ext>（页码零填充），取最后一个 _数字_ 段
	pat := regexp.MustCompile(`_(\d{1,5})_`)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		pageNo := 0
		if matches := pat.FindAllStringSubmatch(name, -1); len(matches) > 0 {
			fmt.Sscanf(matches[len(matches)-1][1], "%d", &pageNo)
		}
		out[pageNo] = append(out[pageNo], filepath.Join(tmp, name))
	}
	return out, cleanup
}

// ---- 页面分类 ----

func analyzePage(r *pdf.Reader, dim types.Dim, pageNo int, imgs []string) PageResult {
	page := r.Page(pageNo)
	content := page.Content()
	textChars := 0
	for _, t := range content.Text {
		textChars += len([]rune(t.S))
	}
	vecRects := len(content.Rect)

	// 判定整页位图（扫描页）
	var bestPath string
	var bestW, bestH int
	for _, ip := range imgs {
		w, h, ok := imageSize(ip)
		if ok && w*h > bestW*bestH {
			bestPath, bestW, bestH = ip, w, h
		}
	}

	if bestPath != "" && isFullPage(bestW, bestH, dim.Width, dim.Height, textChars, vecRects) {
		return scoreScanPage(pageNo, analyzeImage(bestPath))
	}

	// 矢量页
	pr := PageResult{PageNo: pageNo, PageType: TypeNative}
	if textChars > 0 {
		pr.Confidence = 0.95
		pr.Notes = []string{fmt.Sprintf("可提取文本 %d 字", textChars), "无整页位图"}
		pr.Result = "原生电子PDF（矢量文本）"
	} else if vecRects > 0 {
		pr.Confidence = 0.85
		pr.Notes = []string{fmt.Sprintf("矢量图形算符 %d 个", vecRects), "无整页位图"}
		pr.Result = "原生电子PDF（矢量图形）"
	} else {
		pr.Confidence = 0.50
		pr.Notes = []string{"无文本、无矢量图形、无整页位图"}
		pr.Result = "空白页/无显著内容"
	}
	return pr
}

func imageSize(p string) (w, h int, ok bool) {
	f, err := os.Open(p)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// isFullPage 位图是否为整页扫描图：
// 宽高比匹配页面（±15%），且（等效 DPI ≥ 90 或 页面无任何文本/矢量内容）。
// 后者覆盖"页面尺寸=图像像素尺寸"（逻辑 72DPI 页）的生成方式。
func isFullPage(imgW, imgH int, pageW, pageH float64, textChars, vecRects int) bool {
	if pageW <= 0 || pageH <= 0 || imgH <= 0 || imgW <= 0 {
		return false
	}
	imgAR := float64(imgW) / float64(imgH)
	pageAR := pageW / pageH
	if math.Abs(imgAR-pageAR)/pageAR >= 0.15 {
		return false
	}
	effDPI := float64(imgW) / (pageW / 72)
	return effDPI >= 90 || (textChars == 0 && vecRects == 0)
}

// ---- 图像特征分析 ----

type Features struct {
	HalftonePeak   float64 // 一致块的平均峰值比（峰值/均值）；无一致时为最大单块峰
	HalftonePeriod float64 // 对应周期（像素）
	HFNoise        float64 // 高频残差标准差
	Entropy        float64 // 灰度熵（bit）
	DynRange       float64 // p1~p99 动态范围（0~1）
	Consensus      int     // 顶部频率跨块一致的块数（网点是全图性周期结构）
}

const (
	fftBlock  = 256
	maxLong   = 4000 // 仅对超大图缩放，避免重采样破坏网点周期
	htFreqMin = 0.15 // 归一化频率 cycles/px（周期 2~6.7px：打印网点基频区，避开文字结构旁瓣）
	htFreqMax = 0.48
)

func analyzeImage(path string) Features {
	f, err := os.Open(path)
	if err != nil {
		return Features{}
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		return Features{}
	}
	g := toGray(src)
	g = resizeLong(g, maxLong)

	blocks := pickBlocks(g, 3)

	// 每块检测 top1 频率与主导度（top1/top2）
	type det struct {
		f, r1, r2 float64
	}
	dets := make([]det, 0, len(blocks))
	for _, b := range blocks {
		f1, r1, r2 := halftoneDetect(b)
		if r1 > 0 {
			dets = append(dets, det{f1, r1, r2})
		}
	}

	best := Features{HalftonePeak: -1}
	// 跨块一致性：≥2 块 top1 频率落在同一 bin 邻域（±2 bin）且主导度达标
	const domMin = 1.2
	for i := range dets {
		if dets[i].r2 <= 0 || dets[i].r1/dets[i].r2 < domMin {
			continue
		}
		group := []int{i}
		var sumR float64
		for j := range dets {
			if j == i {
				continue
			}
			// 成员块自身也必须主导度达标（孤立文字谐波不计入一致组）
			if dets[j].r2 <= 0 || dets[j].r1/dets[j].r2 < domMin {
				continue
			}
			if math.Abs(dets[j].f-dets[i].f) <= 2.0/fftBlock {
				group = append(group, j)
				sumR += dets[j].r1
			}
		}
		if len(group) > best.Consensus {
			best.Consensus = len(group)
			best.HalftonePeak = (dets[i].r1 + sumR) / float64(len(group))
			best.HalftonePeriod = 1 / dets[i].f
		}
	}
	if best.HalftonePeak < 0 {
		// 无一致组：取最大单块峰（打分阶段会因 Consensus 不足降级为一次扫描）
		for _, d := range dets {
			if d.r1 > best.HalftonePeak {
				best.HalftonePeak = d.r1
				best.HalftonePeriod = 1 / d.f
			}
		}
	}
	if best.HalftonePeak < 0 {
		best.HalftonePeak = 0
	}
	best.HFNoise = hfNoise(g)
	best.Entropy, best.DynRange = histStats(g)
	return best
}

func toGray(src image.Image) *image.Gray {
	if g, ok := src.(*image.Gray); ok && g.Bounds().Min == (image.Point{}) {
		return g
	}
	b := src.Bounds()
	g := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, gg, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			y16 := (299*r + 587*gg + 114*bl) / 1000
			g.SetGray(x, y, color.Gray{Y: uint8(y16 >> 8)})
		}
	}
	return g
}

// resizeLong 双线性缩放，长边 → limit
func resizeLong(g *image.Gray, limit int) *image.Gray {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	if w <= limit && h <= limit {
		return g
	}
	var nw, nh int
	if w >= h {
		nw = limit
		nh = h * limit / w
	} else {
		nh = limit
		nw = w * limit / h
	}
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	out := image.NewGray(image.Rect(0, 0, nw, nh))
	xr := float64(w) / float64(nw)
	yr := float64(h) / float64(nh)
	for y := 0; y < nh; y++ {
		sy := (float64(y)+0.5)*yr - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= h-1 {
			y1 = h - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := (float64(x)+0.5)*xr - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= w-1 {
				x1 = w - 1
			}
			fx := sx - float64(x0)
			v00 := float64(g.GrayAt(x0, y0).Y)
			v10 := float64(g.GrayAt(x1, y0).Y)
			v01 := float64(g.GrayAt(x0, y1).Y)
			v11 := float64(g.GrayAt(x1, y1).Y)
			v := v00*(1-fx)*(1-fy) + v10*fx*(1-fy) + v01*(1-fx)*fy + v11*fx*fy
			out.SetGray(x, y, color.Gray{Y: uint8(v + 0.5)})
		}
	}
	return out
}

// pickBlocks 跨区域取样：按纵向三分，每段取局部方差最大的 256x256 块。
// 跨区域保证表格/图像区与文字区都被覆盖（网点可能只存在于部分区域）。
func pickBlocks(g *image.Gray, n int) [][]float64 {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	type scored struct {
		v float64
		b []float64
	}
	var out [][]float64
	band := h / 3
	for bi := 0; bi < 3 && len(out) < n; bi++ {
		y0 := bi * band
		y1 := y0 + band
		if bi == 2 {
			y1 = h
		}
		var best scored
		found := false
		for by := y0; by+fftBlock <= y1; by += fftBlock / 2 {
			for bx := 0; bx+fftBlock <= w; bx += fftBlock / 2 {
				block := make([]float64, fftBlock*fftBlock)
				var sum, sum2 float64
				for y := 0; y < fftBlock; y++ {
					for x := 0; x < fftBlock; x++ {
						v := float64(g.GrayAt(bx+x, by+y).Y)
						block[y*fftBlock+x] = v
						sum += v
						sum2 += v * v
					}
				}
				mean := sum / float64(len(block))
				varv := sum2/float64(len(block)) - mean*mean
				if !found || varv > best.v {
					best = scored{varv, block}
					found = true
				}
			}
		}
		if found {
			out = append(out, best.b)
		}
	}
	return out
}

// halftoneDetect 对一个块高通预处理后做 2D FFT，返回 top1 峰频率、
// top1 峰均比、以及排除 top1 邻域泄漏后的 top2 峰均比。
// 高通（减 5x5 均值）抑制版面大面积结构，让窄带网点周期分量突出。
func halftoneDetect(block []float64) (f1, r1, r2 float64) {
	N := fftBlock
	hp := highPass(block, N, 2)

	// 去均值，降低直流泄漏
	var mean float64
	for _, v := range hp {
		mean += v
	}
	mean /= float64(len(hp))

	buf := make([]complex128, N*N)
	for i, v := range hp {
		buf[i] = complex(v-mean, 0)
	}
	row := make([]complex128, N)
	for y := 0; y < N; y++ {
		copy(row, buf[y*N:(y+1)*N])
		fftInPlace(row)
		copy(buf[y*N:(y+1)*N], row)
	}
	col := make([]complex128, N)
	for x := 0; x < N; x++ {
		for y := 0; y < N; y++ {
			col[y] = buf[y*N+x]
		}
		fftInPlace(col)
		for y := 0; y < N; y++ {
			buf[y*N+x] = col[y]
		}
	}

	var vals []float64
	type fp struct {
		f, m float64
	}
	var peaks []fp
	for fy := 0; fy < N; fy++ {
		ny := fy
		if ny > N/2 {
			ny = N - ny
		}
		fNormY := float64(ny) / float64(N)
		for fx := 0; fx < N; fx++ {
			nx := fx
			if nx > N/2 {
				nx = N - nx
			}
			fNormX := float64(nx) / float64(N)
			f := math.Hypot(fNormX, fNormY)
			if f < htFreqMin || f > htFreqMax {
				continue
			}
			m := cmplx.Abs(buf[fy*N+fx])
			vals = append(vals, m)
			peaks = append(peaks, fp{f, m})
		}
	}
	if len(vals) == 0 {
		return 0, 0, 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	meanV := sum / float64(len(vals))
	if meanV <= 0 {
		return 0, 0, 0
	}
	sort.Slice(peaks, func(i, j int) bool { return peaks[i].m > peaks[j].m })
	top1 := peaks[0]
	r1 = top1.m / meanV
	// top2：排除 top1 ±2.5 bin 的泄漏邻域
	r2 = 0.0
	for _, p := range peaks[1:] {
		if math.Abs(p.f-top1.f) > 2.5/float64(N) {
			r2 = p.m / meanV
			break
		}
	}
	return top1.f, r1, r2
}

// highPass 原图减去 (2r+1) 盒式模糊，保留高频细节
func highPass(block []float64, n, r int) []float64 {
	blur := make([]float64, len(block))
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			var sum float64
			var cnt float64
			for dy := -r; dy <= r; dy++ {
				yy := y + dy
				if yy < 0 || yy >= n {
					continue
				}
				for dx := -r; dx <= r; dx++ {
					xx := x + dx
					if xx < 0 || xx >= n {
						continue
					}
					sum += block[yy*n+xx]
					cnt++
				}
			}
			blur[y*n+x] = sum / cnt
		}
	}
	out := make([]float64, len(block))
	for i := range block {
		out[i] = block[i] - blur[i]
	}
	return out
}

// fftInPlace 基-2 Cooley-Tukey FFT（len 必须为 2 的幂）
func fftInPlace(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for length := 2; length <= n; length <<= 1 {
		ang := -2 * math.Pi / float64(length)
		wlen := cmplx.Rect(1, ang)
		half := length / 2
		for i := 0; i < n; i += length {
			w := complex(1.0, 0)
			for j := 0; j < half; j++ {
				u := a[i+j]
				v := a[i+j+half] * w
				a[i+j] = u + v
				a[i+j+half] = u - v
				w *= wlen
			}
		}
	}
}

// hfNoise 高频残差标准差（3x3 均值滤波残差，隔点采样）
func hfNoise(g *image.Gray) float64 {
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	if w < 3 || h < 3 {
		return 0
	}
	var sum, sum2, n float64
	for y := 1; y < h-1; y += 2 {
		for x := 1; x < w-1; x += 2 {
			var m float64
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					m += float64(g.GrayAt(x+dx, y+dy).Y)
				}
			}
			m /= 9
			d := float64(g.GrayAt(x, y).Y) - m
			sum += d
			sum2 += d * d
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return math.Sqrt(math.Max(0, sum2/n-(sum/n)*(sum/n)))
}

// histStats 灰度熵 + p1~p99 动态范围
func histStats(g *image.Gray) (entropy, dynRange float64) {
	var hist [256]int
	for _, v := range g.Pix {
		hist[v]++
	}
	total := float64(len(g.Pix))
	for _, c := range hist {
		if c == 0 {
			continue
		}
		p := float64(c) / total
		entropy -= p * math.Log2(p)
	}
	acc := 0
	p1, p99 := 0, 255
	for i, c := range hist {
		acc += c
		if p1 == 0 && float64(acc) >= total*0.01 {
			p1 = i
		}
		if float64(acc) >= total*0.99 {
			p99 = i
			break
		}
	}
	return entropy, float64(p99-p1) / 255
}

// ---- 打分 ----

func scoreScanPage(pageNo int, f Features) PageResult {
	pr := PageResult{PageNo: pageNo}
	notes := []string{
		fmt.Sprintf("网点频带峰值比 %.1f", f.HalftonePeak),
		fmt.Sprintf("峰值周期 %.1fpx", f.HalftonePeriod),
		fmt.Sprintf("跨块一致 %d/%d", f.Consensus, 3),
		fmt.Sprintf("高频噪声 σ=%.2f", f.HFNoise),
		fmt.Sprintf("灰度熵 %.2f", f.Entropy),
		fmt.Sprintf("动态范围 %.2f", f.DynRange),
	}

	peak, period := f.HalftonePeak, f.HalftonePeriod
	periodOK := period >= 2 && period <= 7 // 对应频带 0.15~0.48

	// 网点是全图性周期结构：跨块一致性是判 reprint 的必要条件
	if f.Consensus < 2 {
		pr.PageType = TypeOnce
		pr.Confidence = clamp(0.60+f.HFNoise/10, 0.60, 0.85)
		pr.Result = "原件一次扫描（无跨块一致的网点周期）"
		pr.Notes = append(notes, "孤立峰不构成打印网点证据")
		return pr
	}

	switch {
	case peak >= 8 && periodOK:
		pr.PageType = TypeReprint
		pr.Confidence = clamp(0.60+(peak-8)/25, 0.60, 0.95)
		pr.Result = "扫描→打印→二次扫描（检出半调网点）"
		notes = append(notes, "检出跨块一致的周期性打印网点")
	case peak >= 5.5 && periodOK:
		pr.PageType = TypeReprint
		pr.Confidence = clamp(0.50+(peak-5.5)/10, 0.50, 0.75)
		pr.Result = "疑似二次扫描（弱网点迹象）"
		notes = append(notes, "弱周期网点迹象，建议人工复核")
	default:
		pr.PageType = TypeOnce
		pr.Confidence = clamp(0.60+f.HFNoise/10, 0.60, 0.85)
		pr.Result = "原件一次扫描（网点特征强度不足）"
		notes = append(notes, "峰值强度不足")
	}
	pr.Notes = notes
	return pr
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ---- 文件级结论 ----

func fileVerdict(pages []PageResult) (string, float64) {
	if len(pages) == 0 {
		return TypeError, 0
	}
	count := map[string]int{}
	var confSum float64
	for _, p := range pages {
		count[p.PageType]++
		confSum += p.Confidence
	}
	avg := math.Round(confSum/float64(len(pages))*100) / 100
	if len(count) == 1 {
		for t := range count {
			return t, avg
		}
	}
	// 混合页：含重扫页时突出重扫风险；否则矢量+一次扫描混合
	if count[TypeReprint] > 0 {
		return TypeMixed + "(含" + TypeReprint + ")", avg
	}
	return TypeMixed + "(含" + TypeOnce + "+" + TypeNative + ")", avg
}

// ---- 报告输出 ----

func printReport(results []FileResult, elapsed time.Duration) {
	tally := map[string]int{}

	fmt.Println(strings.Repeat("=", 78))
	fmt.Println("PDF 扫描链路检测报告")
	fmt.Println(strings.Repeat("=", 78))

	for _, fr := range results {
		tally[fr.Verdict]++
		if fr.Err != "" {
			fmt.Printf("[错误] %s\n       %s\n", fr.Path, fr.Err)
			continue
		}
		fmt.Printf("[%s] %s  (共%d页, 置信度 %.2f)\n", fr.Verdict, fr.Path, len(fr.Pages), fr.Confidence)
		for _, p := range fr.Pages {
			fmt.Printf("    p%-3d %-16s conf=%.2f  %s | %s\n",
				p.PageNo, p.PageType, p.Confidence, p.Result, strings.Join(p.Notes, "; "))
		}
	}

	fmt.Println()
	fmt.Println(strings.Repeat("-", 78))
	fmt.Println("汇总")
	fmt.Println(strings.Repeat("-", 78))
	keys := make([]string, 0, len(tally))
	for k := range tally {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %-42s %d 个文件\n", k, tally[k])
	}
	fmt.Printf("  合计 %d 个 PDF，耗时 %s\n", len(results), elapsed.Round(time.Millisecond))
}

// ---- 可疑文件与阈值报告 ----

// SuspiciousItem 可疑文件（判定含 scanned-reprint 且置信度达标）
type SuspiciousItem struct {
	Path       string
	TotalPages int
	SuspPages  []int   // 可疑页码
	MaxConf    float64 // 可疑页最高置信度
	Details    []PageResult
}

func collectSuspicious(results []FileResult, minConf float64) []SuspiciousItem {
	var out []SuspiciousItem
	for _, fr := range results {
		if fr.Err != "" || !strings.Contains(fr.Verdict, TypeReprint) {
			continue
		}
		var item SuspiciousItem
		item.Path = fr.Path
		item.TotalPages = len(fr.Pages)
		for _, p := range fr.Pages {
			if p.PageType == TypeReprint && p.Confidence >= minConf {
				item.SuspPages = append(item.SuspPages, p.PageNo)
				item.Details = append(item.Details, p)
				if p.Confidence > item.MaxConf {
					item.MaxConf = p.Confidence
				}
			}
		}
		if len(item.SuspPages) > 0 {
			out = append(out, item)
		}
	}
	return out
}

type reportData struct {
	GeneratedAt string
	Dir         string
	Threshold   int
	MinConf     float64
	TotalPDFs   int
	Tally       map[string]int
	Elapsed     string
	Items       []SuspiciousItem
}

const reportTmpl = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>PDF 扫描链路检测报告</title>
<style>
  body { font-family: "Microsoft YaHei", sans-serif; margin: 2rem auto; max-width: 1100px; color: #222; padding: 0 1rem; }
  h1 { border-bottom: 3px solid #c0392b; padding-bottom: .4rem; }
  .meta { color: #666; font-size: .92rem; line-height: 1.8; }
  .cards { display: flex; gap: 1rem; margin: 1.2rem 0; flex-wrap: wrap; }
  .card { background: #f7f7f7; border-radius: 8px; padding: .8rem 1.2rem; min-width: 140px; }
  .card b { display: block; font-size: 1.6rem; }
  .card.red b { color: #c0392b; }
  table { border-collapse: collapse; width: 100%; margin-top: .6rem; font-size: .92rem; }
  th, td { border: 1px solid #ddd; padding: .5rem .6rem; text-align: left; vertical-align: top; }
  th { background: #c0392b; color: #fff; }
  tr:nth-child(even) { background: #fafafa; }
  .path { font-family: Consolas, monospace; word-break: break-all; }
  .conf { color: #c0392b; font-weight: bold; }
  .notes { color: #555; font-size: .85rem; }
  .ok { color: #27ae60; }
</style>
</head>
<body>
<h1>PDF 扫描链路检测报告 — 可疑文件清单</h1>
<div class="meta">
  生成时间：{{.GeneratedAt}}<br>
  扫描目录：{{.Dir}}<br>
  触发条件：可疑文件数 ≥ {{.Threshold}}（可疑 = 判定为 scanned-reprint 且置信度 ≥ {{.MinConf}}）<br>
  扫描耗时：{{.Elapsed}}
</div>

<div class="cards">
  <div class="card"><span>扫描 PDF 总数</span><b>{{.TotalPDFs}}</b></div>
  <div class="card red"><span>可疑文件（二次打印）</span><b>{{len .Items}}</b></div>
  {{range $k, $v := .Tally}}<div class="card"><span>{{$k}}</span><b>{{$v}}</b></div>{{end}}
</div>

{{if .Items}}
<h2>可疑文件（{{len .Items}} 个）</h2>
<table>
  <tr><th>#</th><th>文件路径</th><th>总页数</th><th>可疑页</th><th>最高置信度</th><th>检出特征</th></tr>
  {{range $i, $it := .Items}}
  <tr>
    <td>{{inc $i}}</td>
    <td class="path">{{$it.Path}}</td>
    <td>{{$it.TotalPages}}</td>
    <td>{{range $j, $p := $it.SuspPages}}p{{$p}} {{end}}</td>
    <td class="conf">{{printf "%.2f" $it.MaxConf}}</td>
    <td class="notes">
      {{range $it.Details}}
      <b>p{{.PageNo}}</b>：{{.Result}}<br>
      {{range .Notes}}· {{.}}<br>{{end}}
      {{end}}
    </td>
  </tr>
  {{end}}
</table>
{{else}}
<p class="ok">未发现达到置信度要求的可疑文件。</p>
{{end}}

<p class="notes">本报告为技术辅助核验结果，输出为概率/置信度，不可单独作为司法鉴定或合规结论依据。</p>
</body>
</html>`

func inc(i int) int { return i + 1 }

func writeHTMLReport(out, dir string, threshold int, minConf float64, items []SuspiciousItem, results []FileResult, elapsed time.Duration) error {
	tally := map[string]int{}
	for _, fr := range results {
		tally[fr.Verdict]++
	}
	data := reportData{
		GeneratedAt: time.Now().Format("2006-01-02 15:04:05"),
		Dir:         dir,
		Threshold:   threshold,
		MinConf:     minConf,
		TotalPDFs:   len(results),
		Tally:       tally,
		Elapsed:     elapsed.Round(time.Millisecond).String(),
		Items:       items,
	}
	t, err := template.New("report").Funcs(template.FuncMap{"inc": inc}).Parse(reportTmpl)
	if err != nil {
		return err
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	return t.Execute(f, data)
}
