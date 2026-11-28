package homenative

import (
	"context"
	"encoding/json"
	"strings"

	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Contract IDs from the registry in docs/home-native/contracts.md.
const (
	ContractEmbedText        = "hn.embed.text/1"
	ContractEmbedImage       = "hn.embed.image/1"
	ContractClassifyImage    = "hn.classify.image/1"
	ContractFaceRecognize    = "hn.face.recognize/1"
	ContractOCR              = "hn.ocr/1"
	ContractOpenAIEmbeddings = "openai.embeddings/1"
)

// Offering attribute keys from the registry.
const (
	AttrEmbeddingSpace   = "embedding.space"
	AttrEmbeddingDim     = "embedding.dim"
	AttrImageScores      = "image.scores"
	AttrClassifyDomain   = "classify.domain"
	AttrClassifyLabelSet = "classify.label_set"
	AttrOCRLanguages     = "ocr.languages"
	// AttrExecDevice may appear on an offering of any contract. Its value is
	// "gpu" or "cpu", the device class that runs the model.
	AttrExecDevice = "exec.device"
)

// Values of AttrExecDevice.
const (
	ExecDeviceGPU = "gpu"
	ExecDeviceCPU = "cpu"
)

const (
	contentTypeJSON = "application/json"
	contentTypeText = "text/plain; charset=utf-8"
)

// Embedding is the result of hn.embed.text/1 and hn.embed.image/1.
type Embedding struct {
	Vector []float32 `json:"embedding"`
	Space  string    `json:"space"`
	// Scores holds named scalars computed with an image embedding.
	Scores map[string]float32 `json:"scores,omitempty"`
	Model  *pb.ModelRef       `json:"-"`
}

// Classification is the result of hn.classify.image/1.
type Classification struct {
	Labels   []Label      `json:"labels"`
	LabelSet string       `json:"label_set"`
	Model    *pb.ModelRef `json:"-"`
}

// Label is one ranked classification label.
type Label struct {
	Label string  `json:"label"`
	Score float32 `json:"score"`
}

// Faces is the result of hn.face.recognize/1.
type Faces struct {
	Faces []Face       `json:"faces"`
	Space string       `json:"space"`
	Model *pb.ModelRef `json:"-"`
}

// Face is one detected face in pixel coordinates of the decoded image.
type Face struct {
	Box        Box          `json:"box"`
	Confidence float32      `json:"confidence"`
	Landmarks  [][2]float32 `json:"landmarks,omitempty"`
	Embedding  []float32    `json:"embedding"`
}

// Box is an axis-aligned rectangle whose origin is its top-left corner.
type Box struct {
	X      float32 `json:"x"`
	Y      float32 `json:"y"`
	Width  float32 `json:"width"`
	Height float32 `json:"height"`
}

// TextRegions is the result of hn.ocr/1.
type TextRegions struct {
	Regions []TextRegion `json:"regions"`
	Model   *pb.ModelRef `json:"-"`
}

// TextRegion is one recognized line or block of text.
type TextRegion struct {
	Text       string       `json:"text"`
	Confidence float32      `json:"confidence"`
	Polygon    [][2]float32 `json:"polygon"`
}

// EmbedText runs hn.embed.text/1.
func (c *Client) EmbedText(ctx context.Context, text string, sel Selector) (*Embedding, error) {
	return c.embed(ctx, Request{
		Contract: ContractEmbedText, Select: sel, ContentType: contentTypeText, Body: []byte(text),
	})
}

// EmbedImage runs hn.embed.image/1 on one encoded image.
func (c *Client) EmbedImage(ctx context.Context, image []byte, contentType string, sel Selector) (*Embedding, error) {
	return c.embed(ctx, Request{
		Contract: ContractEmbedImage, Select: sel, ContentType: contentType, Body: image,
	})
}

func (c *Client) embed(ctx context.Context, request Request) (*Embedding, error) {
	var result Embedding
	model, err := c.invokeJSON(ctx, request, &result)
	if err != nil {
		return nil, err
	}
	if len(result.Vector) == 0 || result.Space == "" {
		return nil, status.Errorf(codes.Internal, "homenative: %s returned an embedding without values or space", request.Contract)
	}
	if want, ok := request.Select.Attributes[AttrEmbeddingSpace]; ok && result.Space != want {
		return nil, status.Errorf(codes.FailedPrecondition, "homenative: requested embedding space %q, node returned %q", want, result.Space)
	}
	result.Model = model
	return &result, nil
}

// ClassifyImage runs hn.classify.image/1 and returns at most topK labels.
func (c *Client) ClassifyImage(ctx context.Context, image []byte, contentType string, topK int, sel Selector) (*Classification, error) {
	if topK < 1 || topK > 100 {
		return nil, status.Error(codes.InvalidArgument, "homenative: top_k must be from 1 to 100")
	}
	var result Classification
	model, err := c.invokeJSON(ctx, Request{
		Contract: ContractClassifyImage, Select: sel, ContentType: contentType, Body: image,
		Params: map[string]int{"top_k": topK},
	}, &result)
	if err != nil {
		return nil, err
	}
	result.Model = model
	return &result, nil
}

// RecognizeFaces runs hn.face.recognize/1.
func (c *Client) RecognizeFaces(ctx context.Context, image []byte, contentType string, sel Selector) (*Faces, error) {
	var result Faces
	model, err := c.invokeJSON(ctx, Request{
		Contract: ContractFaceRecognize, Select: sel, ContentType: contentType, Body: image,
	}, &result)
	if err != nil {
		return nil, err
	}
	for _, face := range result.Faces {
		if len(face.Embedding) == 0 {
			return nil, status.Error(codes.Internal, "homenative: a face has no embedding")
		}
	}
	result.Model = model
	return &result, nil
}

// OCR runs hn.ocr/1.
func (c *Client) OCR(ctx context.Context, image []byte, contentType string, sel Selector) (*TextRegions, error) {
	var result TextRegions
	model, err := c.invokeJSON(ctx, Request{
		Contract: ContractOCR, Select: sel, ContentType: contentType, Body: image,
	}, &result)
	if err != nil {
		return nil, err
	}
	result.Model = model
	return &result, nil
}

// invokeJSON runs a contract whose response is one JSON item.
func (c *Client) invokeJSON(ctx context.Context, request Request, out any) (*pb.ModelRef, error) {
	response, err := c.Invoke(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(response.Items) != 1 {
		return nil, status.Errorf(codes.Internal, "homenative: %s returned %d items, want 1", request.Contract, len(response.Items))
	}
	if mediaType, _, _ := strings.Cut(response.ContentType, ";"); strings.TrimSpace(mediaType) != contentTypeJSON {
		return nil, status.Errorf(codes.Internal, "homenative: %s returned content type %q", request.Contract, response.ContentType)
	}
	if err := json.Unmarshal(response.Items[0], out); err != nil {
		return nil, status.Errorf(codes.Internal, "homenative: decode %s response: %v", request.Contract, err)
	}
	return response.Model, nil
}
