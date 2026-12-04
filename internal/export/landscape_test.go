package export

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestLandscapePosterUsesFullCover(t *testing.T) {
	encode := func(w, h int) []byte {
		im := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				im.SetRGBA(x, y, color.RGBA{R: 180, G: 80, B: 40, A: 255})
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, im, nil); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	wide := encode(150, 100)
	portrait := encode(60, 100)
	out, err := landscapePoster(wide, portrait)
	if err != nil || !bytes.Equal(out, wide) {
		t.Fatal("full landscape cover changed", err)
	}
	// A stored 60x100 JPEG displayed with EXIF orientation 6 is already landscape.
	app1 := []byte{0xff, 0xe1, 0, 34, 'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 1, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0, 0}
	rotated := append(append(bytes.Clone(portrait[:2]), app1...), portrait[2:]...)
	out, err = landscapePoster(rotated, nil)
	if err != nil {
		t.Fatal(err)
	}
	size, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || size.Width != 100 || size.Height != 60 {
		t.Fatalf("orientation: %+v, %v", size, err)
	}
	for _, body := range [][]byte{portrait, encode(100, 100), nil} {
		out, err = landscapePoster(body, portrait)
		if err != nil {
			t.Fatal(err)
		}
		size, err := jpeg.DecodeConfig(bytes.NewReader(out))
		if err != nil || size.Width != 150 || size.Height != 100 {
			t.Fatalf("fallback dimensions %+v %v", size, err)
		}
		again, err := landscapePoster(body, portrait)
		if err != nil || !bytes.Equal(again, out) {
			t.Fatal("repeat export changed poster", err)
		}
	}
}
