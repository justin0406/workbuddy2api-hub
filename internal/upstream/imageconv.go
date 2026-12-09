package upstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/png"
	"strings"
)

// 出站图片格式兼容层（借鉴 niyouqianma/workbuddy2api-hub 的 wb_image_format）。
//
// 上游视觉接口只收 png/jpeg/gif/webp，客户端把 Windows 截图/画出的 BMP、或 .ico
// 直接塞进 image_url 时会得到 400 "Unsupported file type image/bmp"——错误是上游
// 报的，客户端却以为是网关坏了。这里在出站前把这些格式转成 PNG。
//
// 只做纯 Go 能做的：BMP（自写解码，24/32bpp 无压缩）与内嵌 PNG 的 ICO（解封装）。
// TIFF/SVG/AVIF/HEIC/JP2/TGA 需要 cgo 或外部工具，不在这里转——原样透传，让上游
// 如实报错，不假装支持。
//
// 上限保护：单图 32MiB、总像素 4000 万，超限直接原样透传（宁可让上游拒，也不在
// 网关里解一张能撑爆内存的图）。

const (
	imageConvMaxBytes  = 32 << 20
	imageConvMaxPixels = 40_000_000
	// imageConvMaxEncoded 能解出 ≤ imageConvMaxBytes 字节的 base64 文本长度上界
	// （4 个字符 → 3 字节，padding 只会让实际更短）：E > 4*(M/3+1) ⇒ E/4*3 > M。
	// 超出即**必然**超限，因此在 base64 解码（= 分配 raw）之前就能拦下。
	imageConvMaxEncoded = (imageConvMaxBytes/3 + 1) * 4
)

// 测试注入点（生产恒为 nil，零开销）：用来证明「预检/头部检查拦下 ⇒ 解码从未发生」。
// 不靠耗时或分配量猜——计数器是唯一自证的凭据。
var (
	imageConvOnBase64Decode func()
	imageConvOnPNGDecode    func()
)

// ConvertImageDataURL 把一个 data URL 里的 BMP/ICO 转成 PNG，返回新 URL 与是否转换。
// 非 data URL、已是 png/jpeg/gif/webp、解不开、超限 → 原样返回 false。
func ConvertImageDataURL(url string) (string, bool) {
	const prefix = "data:"
	if !strings.HasPrefix(url, prefix) {
		return url, false
	}
	comma := strings.IndexByte(url, ',')
	if comma < 0 {
		return url, false
	}
	header := url[len(prefix):comma]
	if !strings.Contains(header, "base64") {
		return url, false
	}
	if idx := strings.IndexByte(header, ';'); idx > 0 {
		header = header[:idx]
	}
	// 已知原样透传的格式：零解码直接返回。
	//
	// 旧实现对**所有** data URL 都先整段 base64 解码，再查 32MiB 上限——开关打开后
	// 每一张普通 png/jpeg（客户端截图的绝对多数）都要白白分配一份 raw 副本，而上限是
	// 在分配**之后**才查的，超限图等于先把内存吃满再拒绝。
	if mime := strings.ToLower(strings.TrimSpace(header)); mime == "image/png" || mime == "image/jpeg" {
		return url, false
	}
	// 需要转换的格式（bmp/ico/webp/…）：按**编码后的长度**预检上限，同样不分配。
	payload := url[comma+1:]
	if len(payload) > imageConvMaxEncoded {
		return url, false
	}
	if imageConvOnBase64Decode != nil {
		imageConvOnBase64Decode()
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(raw) == 0 || len(raw) > imageConvMaxBytes {
		return url, false
	}
	img, ok := decodeLegacyImage(raw)
	if !ok {
		return url, false
	}
	if img.Bounds().Dx()*img.Bounds().Dy() > imageConvMaxPixels {
		return url, false
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return url, false
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), true
}

// decodeLegacyImage 识别并解码 BMP / ICO（仅内嵌 PNG 的 ICO）。
func decodeLegacyImage(raw []byte) (image.Image, bool) {
	switch {
	case len(raw) >= 2 && raw[0] == 'B' && raw[1] == 'M':
		return decodeBMP(raw)
	case len(raw) >= 4 && raw[0] == 0 && raw[1] == 0 && raw[2] == 1 && raw[3] == 0:
		return decodeICO(raw)
	}
	return nil, false
}

// decodeBMP 解 24/32bpp 无压缩 BMP（BITMAPINFOHEADER 及以上）。
func decodeBMP(raw []byte) (image.Image, bool) {
	if len(raw) < 54 {
		return nil, false
	}
	pixOff := int(binary.LittleEndian.Uint32(raw[10:14]))
	dibSize := int(binary.LittleEndian.Uint32(raw[14:18]))
	if dibSize < 40 || len(raw) < 14+dibSize {
		return nil, false
	}
	w := int(int32(binary.LittleEndian.Uint32(raw[18:22])))
	hRaw := int32(binary.LittleEndian.Uint32(raw[22:26]))
	comp := binary.LittleEndian.Uint32(raw[30:34])
	bpp := int(binary.LittleEndian.Uint16(raw[28:30]))
	if comp != 0 || (bpp != 24 && bpp != 32) || w <= 0 || hRaw == 0 {
		return nil, false
	}
	topDown := hRaw < 0
	h := int(hRaw)
	if topDown {
		h = -h
	}
	if w*h > imageConvMaxPixels || pixOff < 0 || pixOff >= len(raw) {
		return nil, false
	}
	stride := ((w*bpp/8 + 3) / 4) * 4
	if need := pixOff + stride*h; need > len(raw) || need < 0 {
		return nil, false
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bppBytes := bpp / 8
	for y := 0; y < h; y++ {
		srcY := y
		if !topDown {
			srcY = h - 1 - y // BMP 默认 bottom-up
		}
		row := raw[pixOff+srcY*stride:]
		for x := 0; x < w; x++ {
			p := row[x*bppBytes:]
			o := img.PixOffset(x, y)
			img.Pix[o+0] = p[2] // BMP 是 BGR(A)
			img.Pix[o+1] = p[1]
			img.Pix[o+2] = p[0]
			if bpp == 32 {
				img.Pix[o+3] = p[3]
			} else {
				img.Pix[o+3] = 0xff
			}
		}
	}
	return img, true
}

// decodeICO 从 .ico 里取最大的那一张；只支持内嵌 PNG 的条目（Windows 从 Vista 起
// 用这种写法存大图标），BMP 条目原样跳过。
func decodeICO(raw []byte) (image.Image, bool) {
	if len(raw) < 6+16 {
		return nil, false
	}
	count := int(binary.LittleEndian.Uint16(raw[4:6]))
	if count <= 0 || count > 256 {
		return nil, false
	}
	bestSize, bestOff, bestLen := 0, 0, 0
	for i := 0; i < count; i++ {
		e := 6 + i*16
		if e+16 > len(raw) {
			break
		}
		size := int(binary.LittleEndian.Uint32(raw[e+8 : e+12]))
		off := int(binary.LittleEndian.Uint32(raw[e+12 : e+16]))
		if off <= 0 || size <= 0 || off+size > len(raw) || off >= len(raw) {
			continue
		}
		if size > bestSize {
			bestSize, bestOff, bestLen = size, off, size
		}
	}
	if bestSize == 0 {
		return nil, false
	}
	body := raw[bestOff : bestOff+bestLen]
	if len(body) < 8 || !bytes.Equal(body[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return nil, false
	}
	// 像素上限必须落在 png.Decode **之前**：Decode 会按 IHDR 声明的尺寸先分配整张
	// 像素缓冲，一张 <32MiB 的高压缩巨图足以在网关里先吃掉几个 GB 内存——外层
	// ConvertImageDataURL 的 4000 万像素检查是在拿到 image.Image 之后才做的，形同虚设。
	// DecodeConfig 只读 header，不分配像素。
	cfg, err := png.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, false
	}
	// 用除法而不是 w*h：两者都是 int，相乘在 32 位平台上会溢出成负数直接绕过检查。
	if cfg.Width > imageConvMaxPixels/cfg.Height {
		return nil, false
	}
	if imageConvOnPNGDecode != nil {
		imageConvOnPNGDecode()
	}
	img, err := png.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	return img, true
}
