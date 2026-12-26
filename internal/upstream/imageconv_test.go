package upstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

// makeBMP 造一张 3x2 的 24bpp bottom-up BMP（行尾 4 字节对齐，宽度 3 会带 3 字节 padding）。
func makeBMP(t *testing.T, w, h int) []byte {
	t.Helper()
	stride := ((w*3 + 3) / 4) * 4
	pix := make([]byte, stride*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*stride + x*3
			// BGR：左红、中绿、右蓝（bottom-up，写的时候行序反过来不影响断言）
			switch x {
			case 0:
				pix[o], pix[o+1], pix[o+2] = 0, 0, 255
			case 1:
				pix[o], pix[o+1], pix[o+2] = 0, 255, 0
			default:
				pix[o], pix[o+1], pix[o+2] = 255, 0, 0
			}
		}
	}
	var b bytes.Buffer
	b.WriteString("BM")
	binary.Write(&b, binary.LittleEndian, uint32(54+len(pix)))
	binary.Write(&b, binary.LittleEndian, uint32(0))
	binary.Write(&b, binary.LittleEndian, uint32(54))
	binary.Write(&b, binary.LittleEndian, uint32(40))
	binary.Write(&b, binary.LittleEndian, int32(w))
	binary.Write(&b, binary.LittleEndian, int32(h))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(24))
	binary.Write(&b, binary.LittleEndian, uint32(0))
	binary.Write(&b, binary.LittleEndian, uint32(len(pix)))
	binary.Write(&b, binary.LittleEndian, int32(2835))
	binary.Write(&b, binary.LittleEndian, int32(2835))
	binary.Write(&b, binary.LittleEndian, uint32(0))
	binary.Write(&b, binary.LittleEndian, uint32(0))
	b.Write(pix)
	return b.Bytes()
}

func dataURL(mime string, raw []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

func TestConvertImageDataURLBMP(t *testing.T) {
	url, changed := ConvertImageDataURL(dataURL("image/bmp", makeBMP(t, 3, 2)))
	if !changed {
		t.Fatal("BMP 应被转成 PNG")
	}
	if !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatalf("转码后 MIME 不对：%s", url[:40])
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(url, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("base64 解不开: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("解码不出 PNG: %v", err)
	}
	if img.Bounds().Dx() != 3 || img.Bounds().Dy() != 2 {
		t.Fatalf("尺寸 = %v want 3x2", img.Bounds())
	}
	if got := img.At(0, 0); got != (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("左上像素 = %v want 红（BGR→RGB 通道序要翻过来）", got)
	}
}

func TestConvertImageDataURLPassThrough(t *testing.T) {
	// 已是 PNG：不动。
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	pngURL := dataURL("image/png", buf.Bytes())
	if got, changed := ConvertImageDataURL(pngURL); changed || got != pngURL {
		t.Fatal("PNG 不该被改写")
	}
	// 远程 URL：不动。
	if got, changed := ConvertImageDataURL("https://x/y.bmp"); changed || got != "https://x/y.bmp" {
		t.Fatal("http URL 不该被改写")
	}
	// 不是图片：不动。
	if got, changed := ConvertImageDataURL(dataURL("text/plain", []byte("hello"))); changed || got == "" {
		t.Fatal("非图片不该被改写")
	}
	// 坏 base64：不动。
	bad := "data:image/bmp;base64,!!!!"
	if got, changed := ConvertImageDataURL(bad); changed || got != bad {
		t.Fatal("坏 base64 不该被改写")
	}
}

func TestConvertImageDataURLICO(t *testing.T) {
	// 内嵌 PNG 的 ICO（Windows Vista 起的大图标写法）：解封装出 PNG。
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{0, 255, 0, 255})
	_ = png.Encode(&buf, img)
	inner := buf.Bytes()
	var ico bytes.Buffer
	binary.Write(&ico, binary.LittleEndian, uint16(0))
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	ico.Write([]byte{4, 4, 0, 0})
	binary.Write(&ico, binary.LittleEndian, uint16(1))
	binary.Write(&ico, binary.LittleEndian, uint16(32))
	binary.Write(&ico, binary.LittleEndian, uint32(len(inner)))
	binary.Write(&ico, binary.LittleEndian, uint32(22))
	ico.Write(inner)

	url, changed := ConvertImageDataURL(dataURL("image/x-icon", ico.Bytes()))
	if !changed || !strings.HasPrefix(url, "data:image/png;base64,") {
		t.Fatal("内嵌 PNG 的 ICO 应被解封装成 PNG")
	}
}

// 出站 body 的接线：开关打开时 image_url 里的 BMP 被换掉，关闭时原样。
func TestPrepareBodyConvertsBMPImage(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` +
		dataURL("image/bmp", makeBMP(t, 2, 2)) + `"}}]}]}`)

	ImageFormatConvert.Store(false)
	if out, _, _ := prepareBodyOpt(body, false, false, nil, nil, nil, "cn", nil, "", "", false, 0, "", "", ""); bytes.Contains(out, []byte("data:image/bmp")) == false {
		t.Fatal("关闭开关时应原样透传 BMP")
	}
	ImageFormatConvert.Store(true)
	defer ImageFormatConvert.Store(false)
	out, _, _ := prepareBodyOpt(body, false, false, nil, nil, nil, "cn", nil, "", "", false, 0, "", "", "")
	if bytes.Contains(out, []byte("data:image/bmp")) {
		t.Fatal("打开开关后 BMP 应已被转成 PNG")
	}
	if !bytes.Contains(out, []byte("data:image/png")) {
		t.Fatalf("没看到转码后的 PNG：%s", out)
	}
}
