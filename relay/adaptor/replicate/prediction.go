package replicate

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// pollInterval is the pause between two looks at a running prediction.
const pollInterval = 3 * time.Second

// prediction is Replicate's task object. I is the echoed input and M the metrics of the
// model family.
//
// https://replicate.com/black-forest-labs/flux-pro?prediction=kg1krwsdf9rg80ch1sgsrgq7h8&output=json
// https://replicate.com/meta/meta-llama-3.1-405b-instruct/examples?input=http&output=json
type prediction[I, M any] struct {
	CompletedAt time.Time `json:"completed_at"`
	CreatedAt   time.Time `json:"created_at"`
	DataRemoved bool      `json:"data_removed"`
	Error       string    `json:"error"`
	ID          string    `json:"id"`
	Input       I         `json:"input"`
	Logs        string    `json:"logs"`
	Metrics     M         `json:"metrics"`
	// Output could be `string` or `[]string`
	Output    any            `json:"output"`
	StartedAt time.Time      `json:"started_at"`
	Status    string         `json:"status"`
	URLs      predictionURLs `json:"urls"`
	Version   string         `json:"version"`
}

// predictionURLs are the addresses of a prediction; only a language model has a stream.
type predictionURLs struct {
	Stream string `json:"stream"`
	Get    string `json:"get"`
	Cancel string `json:"cancel"`
}

// output returns the pieces of the finished prediction's output. Returns: the pieces, none
// for a missing output, or an error for an output that is not text.
func (p *prediction[I, M]) output() ([]string, error) {
	switch output := p.Output.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{output}, nil
	case []any:
		pieces := make([]string, len(output))
		for i, piece := range output {
			text, ok := piece.(string)
			if !ok {
				return nil, errors.Errorf("unknown output type: [%T]%v", piece, piece)
			}
			pieces[i] = text
		}
		return pieces, nil
	default:
		return nil, errors.Errorf("unknown output type: [%T]%v", output, output)
	}
}

// createdPrediction reads the answer to a creation request. A status other than 201
// Created is reported by replicateStatusError. Parameters: resp is the answer; the caller
// closes its body. Returns: the prediction and nil, or the error for the client.
func createdPrediction[I, M any](resp *http.Response) (*prediction[I, M], *model.ErrorWithStatusCode) {
	if resp.StatusCode != http.StatusCreated {
		return nil, replicateStatusError(resp)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}
	created := new(prediction[I, M])
	if err = json.Unmarshal(body, created); err != nil {
		return nil, openai.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError)
	}
	return created, nil
}

// await polls the prediction until it ends, and records a failed one that Replicate does
// not charge. Parameters: c is the request context and metered tells whether the metrics
// report billable units. Returns: the succeeded prediction, or an error when it failed,
// was canceled or could not be read.
func (p *prediction[I, M]) await(c *gin.Context, metered func(metrics M) bool) (*prediction[I, M], error) {
	lg := gmw.GetLogger(c)
	for {
		task, err := p.poll(c)
		if err != nil {
			return nil, err
		}
		lg.Debug("replicate task status", zap.String("id", task.ID), zap.String("status", task.Status))
		switch task.Status {
		case "succeeded":
			return task, nil
		case "failed", "canceled":
			recordUnpaidPrediction(c, task.Status, metered(task.Metrics))
			return nil, errors.Errorf("task failed, [%s]%s", task.Status, task.Error)
		}
		time.Sleep(pollInterval)
	}
}

// poll reads the present state of the prediction. Parameters: c is the request context.
// Returns: the state or an error.
func (p *prediction[I, M]) poll(c *gin.Context) (*prediction[I, M], error) {
	req, err := http.NewRequestWithContext(gmw.Ctx(c), http.MethodGet, p.URLs.Get, nil)
	if err != nil {
		return nil, errors.Wrap(err, "new request")
	}
	req.Header.Set("Authorization", "Bearer "+meta.GetByContext(c).APIKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "get task")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, replicateStatusFailure(resp, "get task")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Wrap(err, "read task response")
	}
	task := new(prediction[I, M])
	if err = json.Unmarshal(body, task); err != nil {
		return nil, errors.Wrap(err, "decode task response")
	}
	return task, nil
}
