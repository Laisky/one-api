package replicate

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"net/http"
	"sync"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"golang.org/x/image/webp"
	"golang.org/x/sync/errgroup"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// ImageHandler answers an image creation or remix request: it awaits the prediction,
// downloads its outputs and writes the OpenAI-format image response. Failures after the
// creation go through replicateTaskError.
//
// Parameters:
//   - c: the request context.
//   - resp: the prediction-creation response; the image helper closes its body.
//
// Returns:
//   - *model.ErrorWithStatusCode: the failure, or nil after a delivered response.
//   - *model.Usage: always nil; the image helper bills per image.
func ImageHandler(c *gin.Context, resp *http.Response) (
	*model.ErrorWithStatusCode, *model.Usage) {
	created, failed := createdPrediction[DrawImageRequest, FluxMetrics](resp)
	if failed != nil {
		return failed, nil
	}
	task, err := created.await(c, func(metrics FluxMetrics) bool { return metrics.ImageCount > 0 })
	if err != nil {
		return replicateTaskError(err, "image_task_failed"), nil
	}
	images, err := downloadImages(c, task)
	if err != nil {
		return replicateTaskError(err, "image_task_failed"), nil
	}
	c.JSON(http.StatusOK, &openai.ImageResponse{Created: task.CompletedAt.Unix(), Data: images})
	return nil, nil
}

// downloadImages fetches the outputs of a finished prediction. Images that arrived are
// delivered even when others failed. Parameters: c is the request context and task the
// prediction. Returns: the images in PNG format, or an error when there is none.
func downloadImages(c *gin.Context, task *prediction[DrawImageRequest, FluxMetrics]) ([]openai.ImageData, error) {
	urls, err := task.output()
	if err != nil {
		return nil, errors.Wrap(err, "get output")
	}
	if len(urls) == 0 {
		return nil, errors.New("response output is empty")
	}

	var mu sync.Mutex
	var pool errgroup.Group
	var images []openai.ImageData
	for _, url := range urls {
		pool.Go(func() error {
			data, err := downloadImage(c, url)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			images = append(images, openai.ImageData{B64Json: base64.StdEncoding.EncodeToString(data)})
			return nil
		})
	}
	if err := pool.Wait(); err != nil {
		if len(images) == 0 {
			return nil, errors.WithStack(err)
		}
		gmw.GetLogger(c).Error("some images failed to download", zap.Error(err))
	}
	return images, nil
}

// downloadImage fetches one output image. Parameters: c is the request context and url
// the address of the image. Returns: the image in PNG format or an error.
func downloadImage(c *gin.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(gmw.Ctx(c), http.MethodGet, url, nil)
	if err != nil {
		return nil, errors.Wrap(err, "new request")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "download image")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, replicateStatusFailure(resp, "download image")
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Wrap(err, "read image")
	}
	data, err = ConvertImageToPNG(data)
	return data, errors.Wrap(err, "convert image")
}

// ConvertImageToPNG converts a JPEG or WebP image to PNG format. Parameters: data is the
// image. Returns: the PNG image, which is data itself when it is one already, or an error.
func ConvertImageToPNG(data []byte) ([]byte, error) {
	if bytes.HasPrefix(data, []byte("\x89PNG")) {
		return data, nil
	}

	var decoded image.Image
	var err error
	if bytes.HasPrefix(data, []byte("\xff\xd8\xff")) {
		decoded, _, err = image.Decode(bytes.NewReader(data))
		err = errors.Wrap(err, "decode jpeg")
	} else {
		decoded, err = webp.Decode(bytes.NewReader(data))
		err = errors.Wrap(err, "decode webp")
	}
	if err != nil {
		return nil, err
	}

	var converted bytes.Buffer
	if err := png.Encode(&converted, decoded); err != nil {
		return nil, errors.Wrap(err, "encode png")
	}
	return converted.Bytes(), nil
}
