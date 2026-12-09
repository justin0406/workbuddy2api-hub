// imageconv_guard_test.go 上限保护必须发生在**分配之前**的两条回归。
//
//  1. ICO 内嵌 PNG：4000 万像素上限旧实现在 png.Decode 之后（外层 ConvertImageDataURL
//     拿到 image.Image 才查），一张 <32MiB 的高压缩巨图会先按 IHDR 声明的尺寸分配整张
//     像素缓冲——保护形同虚设。
//  2. 开关打开后普通 png/jpeg 也整段 base64 解码，且 32MiB 上限是解码（=分配）之后才查。
//
// 两条都用**计数器**自证「解码从未被调用」，不靠耗时/分配量猜。
package upstream

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// patchIHDR 改写 PNG 第一个 chunk（IHDR）声明的宽高并重算 CRC，得到「header 声明
// 超大、实际数据只有 1x1」的畸形图。IHDR 布局：8..12 length、12..16 "IHDR"、
// 16..29 data（宽 4B BE、高 4B BE + 5 个单字节字段）、29..33 CRC32(type+data)。
func patchIHDR(t *testing.T, pngBytes []byte, w, h uint32) []byte {
	t.Helper()
	if !bytes.HasPrefix(pngBytes, pngMagic) {
		t.Fatal("输入不是 PNG")
	}
	if len(pngBytes) < 33 {
		t.Fatal("PNG 太短，没有 IHDR")
	}
	b := append([]byte(nil), pngBytes...)
	if got := binary.BigEndian.Uint32(b[8:12]); got != 13 {
		t.Fatalf("IHDR length = %d want 13", got)
	}
	if string(b[12:16]) != "IHDR" {
		t.Fatalf("第一个 chunk 不是 IHDR：%q", b[12:16])
	}
	binary.BigEndian.PutUint32(b[16:20], w)
	binary.BigEndian.PutUint32(b[20:24], h)
	binary.BigEndian.PutUint32(b[29:33], crc32.ChecksumIEEE(b[12:29]))
	return b
}

// wrapICO 把一个 PNG 包成「单条目、内嵌 PNG」的 .ico（Windows Vista 起的大图标写法）。
func wrapICO(inner []byte) []byte {
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, uint16(0))
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	ico.Write([]byte{0, 0, 0, 0}) // 宽高 0 = 由图像自述
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	binary.Write(&ico, binary.LittleEndian, uint16(32))
	binary.Write(&ico, binary.LittleEndian, uint32(len(inner)))
	binary.Write(&ico, binary.LittleEndian, uint32(22))
	ico.Write(inner)
	return ico.Bytes()
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestConvertImageDataURLRejectsHugeICOPNGBeforeDecode header 声明超像素的 ICO 内嵌 PNG
// 必须在 png.Decode **之前**被拒：解码被调用即意味着像素缓冲已按声明尺寸分配。
func TestConvertImageDataURLRejectsHugeICOPNGBeforeDecode(t *testing.T) {
	// 30000x30000 = 9e8 像素 > 4000 万；真实数据只有 1x1，整包远小于 32MiB。
	inner := patchIHDR(t, tinyPNG(t), 30000, 30000)
	// 自证 payload 真的长成「header 声明巨图」——否则这个测试可能只是撞上了别的拒绝理由。
	cfg, err := png.DecodeConfig(bytes.NewReader(inner))
	if err != nil {
		t.Fatalf("构造的 IHDR 不可解析，测试前提不成立: %v", err)
	}
	if cfg.Width != 30000 || cfg.Height != 30000 {
		t.Fatalf("IHDR 声明 = %dx%d want 30000x30000", cfg.Width, cfg.Height)
	}
	url := dataURL("image/x-icon", wrapICO(inner))

	decodes := 0
	imageConvOnPNGDecode = func() { decodes++ }
	defer func() { imageConvOnPNGDecode = nil }()

	got, changed := ConvertImageDataURL(url)
	if changed || got != url {
		t.Fatal("超像素的 ICO 内嵌 PNG 应被原样拒绝")
	}
	if decodes != 0 {
		t.Fatalf("png.Decode 被调用 %d 次：像素上限必须在解码（= 分配整张像素缓冲）之前生效", decodes)
	}
}

// TestConvertImageDataURLRejectsZeroHeightICO Height 为 0 时 DecodeConfig 不会报错，
// 但 maxPixels/Height 是除零——必须显式挡掉。
func TestConvertImageDataURLRejectsZeroHeightICO(t *testing.T) {
	inner := patchIHDR(t, tinyPNG(t), 1, 0)
	url := dataURL("image/x-icon", wrapICO(inner))

	decodes := 0
	imageConvOnPNGDecode = func() { decodes++ }
	defer func() { imageConvOnPNGDecode = nil }()

	if got, changed := ConvertImageDataURL(url); changed || got != url {
		t.Fatal("Height=0 的 ICO 应被原样拒绝")
	}
	if decodes != 0 {
		t.Fatalf("png.Decode 被调用 %d 次", decodes)
	}
}

// TestConvertImageDataURLSkipsDecodeForPNGAndJPEG 已知原样透传的 MIME 在开关打开时
// **零解码**（旧实现对每张普通截图都要白白分配一份 raw 副本）。
func TestConvertImageDataURLSkipsDecodeForPNGAndJPEG(t *testing.T) {
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		url  string
	}{
		{"png", dataURL("image/png", tinyPNG(t))},
		{"jpeg", dataURL("image/jpeg", jbuf.Bytes())},
		{"png 大写 MIME", dataURL("IMAGE/PNG", tinyPNG(t))},
		// MIME 声称 jpeg、内容是别的东西：仍然零解码（按声明的 MIME 直接透传）。
		{"jpeg 内容不是 jpeg", dataURL("image/jpeg", []byte("not a jpeg at all"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decodes := 0
			imageConvOnBase64Decode = func() { decodes++ }
			defer func() { imageConvOnBase64Decode = nil }()

			got, changed := ConvertImageDataURL(tc.url)
			if changed || got != tc.url {
				t.Fatalf("png/jpeg 不该被改写（got=%q）", got)
			}
			if decodes != 0 {
				t.Fatalf("base64 解码被调用 %d 次：已知透传格式必须零解码", decodes)
			}
		})
	}
}

// TestConvertImageDataURLPrecheckRejectsOversizeBeforeDecode 超限必须按**编码后长度**
// 预检拦下，而不是解码（分配 32MiB+）之后才查。
func TestConvertImageDataURLPrecheckRejectsOversizeBeforeDecode(t *testing.T) {
	// 'A' 是合法 base64 字符；长度超过上界 ⇒ 解出来必然超 32MiB。
	payload := strings.Repeat("A", imageConvMaxEncoded+1)
	url := "data:image/bmp;base64," + payload

	decodes := 0
	imageConvOnBase64Decode = func() { decodes++ }
	defer func() { imageConvOnBase64Decode = nil }()

	got, changed := ConvertImageDataURL(url)
	if changed || got != url {
		t.Fatal("超限图片应被预检原样拒绝")
	}
	if decodes != 0 {
		t.Fatalf("base64 解码被调用 %d 次：上限必须在分配之前查", decodes)
	}
}

// TestConvertImageDataURLStillDecodesConvertibleFormats 计数器不是死代码：真需要转换的
// 格式（BMP）确实走一次解码并被转成 PNG，且内嵌 PNG 的 ICO 确实走一次 png.Decode。
func TestConvertImageDataURLStillDecodesConvertibleFormats(t *testing.T) {
	b64, pngDecodes := 0, 0
	imageConvOnBase64Decode = func() { b64++ }
	imageConvOnPNGDecode = func() { pngDecodes++ }
	defer func() {
		imageConvOnBase64Decode = nil
		imageConvOnPNGDecode = nil
	}()

	if _, changed := ConvertImageDataURL(dataURL("image/bmp", makeBMP(t, 3, 2))); !changed {
		t.Fatal("BMP 应被转成 PNG")
	}
	if b64 != 1 {
		t.Fatalf("BMP 的 base64 解码次数 = %d want 1", b64)
	}
	if pngDecodes != 0 {
		t.Fatalf("BMP 不该走 png.Decode（got %d）", pngDecodes)
	}

	if _, changed := ConvertImageDataURL(dataURL("image/x-icon", wrapICO(tinyPNG(t)))); !changed {
		t.Fatal("内嵌 PNG 的 ICO 应被解封装")
	}
	if b64 != 2 || pngDecodes != 1 {
		t.Fatalf("ICO 计数 = base64:%d png:%d want 2 / 1", b64, pngDecodes)
	}
}
