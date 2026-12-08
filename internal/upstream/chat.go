package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/google/uuid"
)

type chatContextText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type extraModelConfig struct {
	IsReasoning bool   `json:"is_reasoning"`
	Key         string `json:"key"`
	IsVL        bool   `json:"is_vl,omitempty"`
}

type originalContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatContextExtra struct {
	ModelConfig     extraModelConfig `json:"modelConfig"`
	OriginalContent originalContent  `json:"originalContent"`
}

type chatContext struct {
	Extra chatContextExtra `json:"extra"`
	Text  chatContextText  `json:"text"`
}

type modelConfig struct {
	Key         string `json:"key"`
	IsVL        bool   `json:"is_vl"`
	IsReasoning bool   `json:"is_reasoning"`
	Source      string `json:"source"`
}

type chatParameters = json.RawMessage

type business struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	BeginAt interface{} `json:"begin_at"`
}

// ChatRequestBody is the Qoder chat request payload sent to the gateway.
// Field order matches the reference client for consistent serialization.
type ChatRequestBody struct {
	RequestID         string          `json:"request_id"`
	RequestSetID      string          `json:"request_set_id"`
	ChatRecordID      string          `json:"chat_record_id"`
	Stream            bool            `json:"stream"`
	ChatTask          string          `json:"chat_task"`
	ChatContext       chatContext     `json:"chat_context"`
	SessionID         string          `json:"session_id"`
	Source            int             `json:"source"`
	Version           string          `json:"version"`
	AliyunUserType    string          `json:"aliyun_user_type"`
	SessionType       string          `json:"session_type"`
	AgentID           string          `json:"agent_id"`
	TaskID            string          `json:"task_id"`
	ModelConfig       modelConfig     `json:"model_config"`
	Messages          []QoderMessage  `json:"messages"`
	Business          business        `json:"business"`
	Parameters        chatParameters  `json:"parameters"`
	Tools             json.RawMessage `json:"tools,omitempty"`
	ParallelToolCalls json.RawMessage `json:"parallel_tool_calls,omitempty"`
}

func newRequestBody() *ChatRequestBody {
	return &ChatRequestBody{
		Stream:   true,
		ChatTask: "FREE_INPUT",
		ChatContext: chatContext{
			Extra: chatContextExtra{
				ModelConfig: extraModelConfig{
					IsReasoning: false,
					Key:         "lite",
				},
				OriginalContent: originalContent{
					Type: "text",
					Text: "",
				},
			},
			Text: chatContextText{
				Type: "text",
				Text: "",
			},
		},
		Source:         1,
		Version:        "3",
		AliyunUserType: "personal_standard",
		SessionType:    "qodercli",
		AgentID:        "agent_common",
		TaskID:         "common",
		ModelConfig: modelConfig{
			Key:         "lite",
			IsVL:        false,
			IsReasoning: false,
			Source:      "system",
		},
		Messages: []QoderMessage{},
		Business: business{
			Name: "hi",
		},
	}
}

// UsageSink receives the gateway usage frame of a completed request.
type UsageSink func(u *Usage)

// ChatOptions supplies resolved catalog/config inputs for a single chat call.
type ChatOptions struct {
	Entry           ModelEntry
	ExternalModel   string
	ReasoningConfig ReasoningConfig
	UsageSink       UsageSink
}

// ChatBuildResult holds the constructed upstream request and derived flags.
type ChatBuildResult struct {
	Body         *ChatRequestBody
	ToolsEnabled bool
	Reasoning    ReasoningResolution
	ImageCount   int
}

// BuildChatRequest constructs a Qoder ChatRequestBody from an OpenAI request map,
// resolved ModelEntry, and ReasoningConfig.
func BuildChatRequest(identity *AuthIdentity, entry ModelEntry, externalModel string, reqBody map[string]interface{}, reasoningCfg ReasoningConfig) (*ChatBuildResult, error) {
	if identity == nil {
		return nil, fmt.Errorf("session not bootstrapped")
	}
	if entry.Key == "" {
		return nil, &RequestParamError{Msg: "resolved model entry has empty upstream key"}
	}

	res, err := ResolveReasoning(reqBody, entry.Thinking, reasoningCfg)
	if err != nil {
		return nil, err
	}
	params, err := BuildParameters(reqBody, res)
	if err != nil {
		return nil, err
	}

	messages := extractMessages(reqBody["messages"])
	body := newRequestBody()
	nid := uuid.New().String()
	body.RequestID = nid
	body.ChatRecordID = nid
	body.RequestSetID = uuid.New().String()
	body.SessionID = uuid.New().String()
	body.Stream = true
	body.AliyunUserType = identity.UserType
	body.ModelConfig.Key = entry.Key
	body.ChatContext.Extra.ModelConfig.Key = entry.Key
	body.Parameters = params
	body.ModelConfig.IsReasoning = res.IsReasoning
	body.ChatContext.Extra.ModelConfig.IsReasoning = res.IsReasoning
	body.Business.ID = uuid.New().String()
	body.Business.BeginAt = time.Now().UnixMilli()

	prompt := ExtractLatestUserPrompt(messages)
	body.ChatContext.Text.Text = prompt
	body.ChatContext.Extra.OriginalContent.Text = prompt
	body.Business.Name = truncateRunes(prompt, 30)

	toolsEnabled := applyToolConfig(body, reqBody)
	body.Messages = BuildQoderMessages(messages, prompt, toolsEnabled)

	imgCount := 0
	for _, m := range messages {
		imgCount += len(ExtractMessageImages(m))
	}
	if imgCount > 0 {
		if !entry.IsVL {
			modelLabel := externalModel
			if modelLabel == "" {
				modelLabel = entry.ID
			}
			return nil, &RequestParamError{Msg: fmt.Sprintf("Image input is not supported by model '%s'.", modelLabel)}
		}
		body.ModelConfig.IsVL = true
		body.ChatContext.Extra.ModelConfig.IsVL = true
	}

	return &ChatBuildResult{
		Body:         body,
		ToolsEnabled: toolsEnabled,
		Reasoning:    res,
		ImageCount:   imgCount,
	}, nil
}

// Chat executes one OpenAI chat completion request against Qoder's upstream gateway,
// writing streaming SSE or sync JSON to w. Errors returned before any SSE byte is
// written leave w completely untouched so the caller can fail over or map status codes.
func (c *Client) Chat(ctx context.Context, w http.ResponseWriter, reqBody map[string]interface{}, opts ChatOptions) error {
	if err := c.EnsureFreshSession(ctx); err != nil {
		return err
	}
	identity := c.currentIdentity()
	if identity == nil {
		return fmt.Errorf("session not bootstrapped")
	}

	extModel := opts.ExternalModel
	if extModel == "" {
		extModel = opts.Entry.ID
	}

	built, err := BuildChatRequest(identity, opts.Entry, extModel, reqBody, opts.ReasoningConfig)
	if err != nil {
		return err
	}
	if built.Reasoning.Adjusted {
		log.Printf("[upstream] reasoning adjusted: account=%s model=%s %s", c.Label(), extModel, built.Reasoning.Reason)
	}

	jsonBody, err := marshalNoEscape(built.Body)
	if err != nil {
		return err
	}

	urlStr := ChatURL(c.Region)
	extraHeaders := map[string]string{
		"x-model-key":    opts.Entry.Key,
		"x-model-source": built.Body.ModelConfig.Source,
	}
	if built.Body.ModelConfig.Source == "" {
		extraHeaders["x-model-source"] = "system"
	}

	select {
	case c.chatSlots <- struct{}{}:
	default:
		log.Printf("[upstream] all %d slot(s) busy on %s; queuing request", cap(c.chatSlots), c.Label())
		select {
		case c.chatSlots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { <-c.chatSlots }()
	c.inFlight.Add(1)
	defer c.inFlight.Add(-1)

	reqID := "chatcmpl-" + uuid.New().String()[:24]
	created := time.Now().Unix()
	stream, _ := reqBody["stream"].(bool)
	if stream {
		return c.handleStream(ctx, w, jsonBody, urlStr, extraHeaders, reqID, created, extModel, built.ToolsEnabled, StreamIncludeUsage(reqBody), opts.UsageSink)
	}
	return c.handleSync(ctx, w, jsonBody, urlStr, extraHeaders, reqID, created, extModel, built.ToolsEnabled, opts.UsageSink)
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
