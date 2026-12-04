package export

import (
	"bytes"
	"image"
	"image/jpeg"

	"github.com/disintegration/imaging"
)

// landscapePoster uses the full cover behind Miyabi's library thumbnail. Cached
// covers are JPEGs. Keep ordinary landscape covers lossless, and apply EXIF
// before sizing locally restored JPEGs that still carry camera metadata.
func landscapePoster(cover, poster []byte) ([]byte, error) {
	for _, body := range [][]byte{cover, poster} {
		size, err := jpeg.DecodeConfig(bytes.NewReader(body))
		if err != nil {
			continue
		}
		if size.Width > size.Height && !bytes.Contains(body, []byte("Exif\x00\x00")) {
			return body, nil
		}
		src, err := imaging.Decode(bytes.NewReader(body), imaging.AutoOrientation(true))
		if err != nil {
			return nil, err
		}
		if src.Bounds().Dx() > src.Bounds().Dy() {
			return encodePrimary(src)
		}
		height := min(src.Bounds().Dy(), 1200)
		width := max(2, height*3/2)
		// Fit the original over a blurred copy so portrait art keeps its proportions.
		backdrop := imaging.Fill(src, 96, 64, imaging.Center, imaging.Linear)
		backdrop = imaging.AdjustBrightness(imaging.Blur(backdrop, 5), -25)
		canvas := imaging.Resize(backdrop, width, height, imaging.Linear)
		foreground := imaging.Resize(src, 0, height, imaging.Lanczos)
		result := imaging.Paste(canvas, foreground, image.Pt((width-foreground.Bounds().Dx())/2, 0))
		return encodePrimary(result)
	}
	return poster, nil
}

func encodePrimary(img image.Image) ([]byte, error) {
	var out bytes.Buffer
	err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 90})
	return out.Bytes(), err
}
