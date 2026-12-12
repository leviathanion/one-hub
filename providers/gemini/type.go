package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"one-api/common"
	"one-api/common/storage"
	"one-api/common/utils"
	"one-api/providers/base"
	"one-api/types"
	"strings"
)

const GeminiImageSymbol = "![one-hub-gemini-image]"

const geminiImageUploadError = "image upload err"

const (
	ModalityTEXT  = "TEXT"
	ModalityAUDIO = "AUDIO"
	ModalityIMAGE = "IMAGE"
	ModalityVIDEO = "VIDEO"
)

type GeminiChatRequest struct {
	Model             string                     `json:"-"`
	Stream            bool                       `json:"-"`
	Contents          []GeminiChatContent        `json:"contents"`
	SafetySettings    []GeminiChatSafetySettings `json:"safetySettings,omitempty"`
	GenerationConfig  GeminiChatGenerationConfig `json:"generationConfig,omitempty"`
	Tools             []GeminiChatTools          `json:"tools,omitempty"`
	ToolConfig        *GeminiToolConfig          `json:"toolConfig,omitempty"`
	SystemInstruction any                        `json:"systemInstruction,omitempty"`
	CachedContent     string                     `json:"cachedContent,omitempty"`

	JsonRaw []byte `json:"-"`
}

func (r *GeminiChatRequest) UsesCachedContent() bool {
	return r != nil && strings.TrimSpace(r.CachedContent) != ""
}

func (r *GeminiChatRequest) UsesInputImages() bool {
	if r == nil {
		return false
	}
	for _, content := range r.Contents {
		for _, part := range content.Parts {
			if part.usesInputImage() {
				return true
			}
			if part.FunctionResponse != nil {
				// 工具附件同样属于输入图片；仅观察媒体，不解释工具 response 的业务 JSON。
				var media []GeminiPart
				_ = json.Unmarshal(part.FunctionResponse.Parts, &media)
				for _, attachment := range media {
					if attachment.usesInputImage() {
						return true
					}
				}
			}
		}
	}
	return false
}

func (p GeminiPart) usesInputImage() bool {
	mimeType := ""
	if p.InlineData != nil {
		mimeType = p.InlineData.MimeType
	} else if p.FileData != nil {
		mimeType = p.FileData.MimeType
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/")
}

func (r *GeminiChatRequest) ApplyUsageRequirements(usage *types.Usage) {
	applyGeminiUsageRequirements(usage, r.UsesCachedContent(), r.UsesInputImages())
}

func (r *GeminiChatRequest) UsesGoogleSearch() bool {
	if r == nil {
		return false
	}
	for _, tool := range r.Tools {
		if tool.GoogleSearch != nil {
			return true
		}
	}
	return false
}

// UsesGoogleSearchInRaw recognizes both ProtoJSON spellings of the native
// Gemini grounding tool. Native relay requests keep their original body for
// the provider, so this check intentionally observes the raw envelope without
// rewriting or narrowing it.
func (r *GeminiChatRequest) UsesGoogleSearchInRaw(raw []byte) bool {
	if r != nil && r.UsesGoogleSearch() {
		return true
	}
	return rawGeminiGoogleSearch(raw)
}

func rawGeminiGoogleSearch(raw []byte) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var envelope struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false
	}
	for _, tool := range envelope.Tools {
		for _, field := range []string{"googleSearch", "google_search"} {
			value, ok := tool[field]
			if !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				continue
			}
			return true
		}
	}
	return false
}

type GeminiToolConfig struct {
	FunctionCallingConfig *GeminiFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

type GeminiFunctionCallingConfig struct {
	Model                string `json:"model,omitempty"`
	AllowedFunctionNames any    `json:"allowedFunctionNames,omitempty"`
}
type GeminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type GeminiFileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileUri  string `json:"fileUri,omitempty"`
}

type GeminiPart struct {
	FunctionCall        *GeminiFunctionCall            `json:"functionCall,omitempty"`
	FunctionResponse    *GeminiFunctionResponse        `json:"functionResponse,omitempty"`
	Text                string                         `json:"text,omitempty"`
	InlineData          *GeminiInlineData              `json:"inlineData,omitempty"`
	FileData            *GeminiFileData                `json:"fileData,omitempty"`
	ExecutableCode      *GeminiPartExecutableCode      `json:"executableCode,omitempty"`
	CodeExecutionResult *GeminiPartCodeExecutionResult `json:"codeExecutionResult,omitempty"`
	Thought             bool                           `json:"thought,omitempty"` // 是否是思考内容
	ThoughtSignature    json.RawMessage                `json:"thoughtSignature,omitempty"`
	MediaResolution     json.RawMessage                `json:"mediaResolution,omitempty"`
	VideoMetadata       json.RawMessage                `json:"videoMetadata,omitempty"`
}

type GeminiPartExecutableCode struct {
	Language string `json:"language,omitempty"`
	Code     string `json:"code,omitempty"`
}

type GeminiPartCodeExecutionResult struct {
	Outcome string `json:"outcome,omitempty"`
	Output  string `json:"output,omitempty"`
}

type GeminiFunctionCall struct {
	ID   json.RawMessage `json:"id,omitempty"`
	Name string          `json:"name,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
}

func geminiToolArgs(arguments string) string {
	if arguments == "" {
		return "{}"
	}
	return arguments
}

type chatCandidateState struct {
	toolCount  int
	hasContent bool
	afterBlock bool
}

func chatToolID(raw json.RawMessage) (string, error) {
	var id string
	if len(raw) > 0 && json.Unmarshal(raw, &id) != nil {
		return "", errors.New("Gemini function call ID cannot be represented as a Chat tool call ID")
	}
	if id == "" {
		id = "call_" + utils.GetRandomString(24)
	}
	return id, nil
}

// 按 part 顺序投影；普通文本的边界不是换行，只有代码和媒体块需分隔。
func (s *chatCandidateState) project(candidate GeminiChatCandidate, request *types.ChatCompletionRequest, emit func(types.ChatCompletionStreamChoiceDelta) error) (string, error) {
	legacy := request.GetFunctionCate() == "function"
	if legacy {
		calls := s.toolCount
		for _, part := range candidate.Content.Parts {
			if part.FunctionCall != nil {
				calls++
			}
		}
		if calls > 1 {
			return "", errors.New("multiple Gemini calls cannot be represented by a single function_call")
		}
	}
	for _, part := range candidate.Content.Parts {
		var delta types.ChatCompletionStreamChoiceDelta
		block := false
		switch {
		case part.FunctionCall != nil:
			call := part.FunctionCall
			function := &types.ChatCompletionToolCallsFunction{Name: call.Name, Arguments: geminiToolArgs(string(call.Args))}
			if legacy {
				delta.FunctionCall = function
			} else {
				id, err := chatToolID(call.ID)
				if err != nil {
					return "", err
				}
				delta.ToolCalls = []*types.ChatCompletionToolCalls{{
					Id: id, Index: s.toolCount, Type: types.ToolChoiceTypeFunction, Function: function,
				}}
			}
			s.toolCount++
		case part.InlineData != nil:
			if !strings.HasPrefix(part.InlineData.MimeType, "image/") {
				continue
			}
			delta.Image = []types.MultimediaData{{Data: part.InlineData.Data}}
			url := ""
			if imageData, err := base64.StdEncoding.DecodeString(part.InlineData.Data); err == nil {
				url = storage.Upload(imageData, utils.GetUUID()+".png")
			}
			if url == "" {
				url = geminiImageUploadError
			}
			delta.Content = fmt.Sprintf("%s(%s)", GeminiImageSymbol, url)
			block = true
		case part.ExecutableCode != nil:
			delta.Content = "```" + part.ExecutableCode.Language + "\n" + part.ExecutableCode.Code + "\n```"
			block = true
		case part.CodeExecutionResult != nil:
			delta.Content = "```output\n" + part.CodeExecutionResult.Output + "\n```"
			block = true
		case part.Text == "":
			continue
		case part.Thought:
			delta.ReasoningContent = part.Text
		default:
			delta.Content = part.Text
		}
		if delta.Content != "" {
			if s.hasContent && (block || s.afterBlock) {
				delta.Content = "\n" + delta.Content
			}
			s.hasContent, s.afterBlock = true, block
		}
		if err := emit(delta); err != nil {
			return "", err
		}
	}
	if candidate.GroundingMetadata != nil && showGoogleSearchMeta(request) {
		if markdown := formatGroundingMetadataAsMarkdown(candidate.GroundingMetadata); markdown != "" {
			if s.hasContent {
				markdown = "\n\n" + markdown
			}
			if err := emit(types.ChatCompletionStreamChoiceDelta{Content: markdown}); err != nil {
				return "", err
			}
		}
	}
	if candidate.FinishReason == nil {
		return "", nil
	}
	reason := ConvertFinishReason(strings.TrimSpace(*candidate.FinishReason))
	if reason == types.FinishReasonStop && s.toolCount > 0 {
		if legacy {
			return types.FinishReasonFunctionCall, nil
		}
		return types.FinishReasonToolCalls, nil
	}
	return reason, nil
}

func (candidate GeminiChatCandidate) toOpenAIChoice(request *types.ChatCompletionRequest) (types.ChatCompletionChoice, error) {
	var state chatCandidateState
	var content, reasoning strings.Builder
	message := types.ChatCompletionMessage{Role: types.ChatMessageRoleAssistant}
	reason, err := state.project(candidate, request, func(delta types.ChatCompletionStreamChoiceDelta) error {
		content.WriteString(delta.Content)
		reasoning.WriteString(delta.ReasoningContent)
		message.Image = append(message.Image, delta.Image...)
		message.ToolCalls = append(message.ToolCalls, delta.ToolCalls...)
		if delta.FunctionCall != nil {
			message.FunctionCall = delta.FunctionCall
		}
		return nil
	})
	if err != nil {
		return types.ChatCompletionChoice{}, err
	}
	if reason == "" {
		return types.ChatCompletionChoice{}, errors.New("Gemini candidate has no finish reason")
	}
	message.Content = content.String()
	message.ReasoningContent = reasoning.String()
	return types.ChatCompletionChoice{Index: int(candidate.Index), Message: message, FinishReason: reason}, nil
}

type GeminiFunctionResponse struct {
	Name         string          `json:"name,omitempty"`
	Response     any             `json:"response,omitempty"`
	WillContinue json.RawMessage `json:"willContinue,omitempty"`
	Scheduling   json.RawMessage `json:"scheduling,omitempty"`
	Parts        json.RawMessage `json:"parts,omitempty"`
	ID           json.RawMessage `json:"id,omitempty"`
}

type GeminiFunctionResponseContent struct {
	Name    string `json:"name,omitempty"`
	Content string `json:"content,omitempty"`
}

type GeminiChatContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []GeminiPart `json:"parts,omitempty"`
}

type GeminiChatSafetySettings struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type GeminiChatTools struct {
	FunctionDeclarations  []types.ChatCompletionFunction `json:"functionDeclarations,omitempty"`
	CodeExecution         *GeminiCodeExecution           `json:"codeExecution,omitempty"`
	GoogleSearch          any                            `json:"googleSearch,omitempty"`
	UrlContext            any                            `json:"urlContext,omitempty"`
	GoogleSearchRetrieval any                            `json:"googleSearchRetrieval,omitempty"`
}

type GeminiCodeExecution struct {
}

type GeminiChatGenerationConfig struct {
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"topP,omitempty"`
	TopK               *float64        `json:"topK,omitempty"`
	MaxOutputTokens    int             `json:"maxOutputTokens,omitempty"`
	CandidateCount     int             `json:"candidateCount,omitempty"`
	StopSequences      []string        `json:"stopSequences,omitempty"`
	ResponseMimeType   string          `json:"responseMimeType,omitempty"`
	ResponseSchema     any             `json:"responseSchema,omitempty"`
	ResponseModalities []string        `json:"responseModalities,omitempty"`
	ThinkingConfig     *ThinkingConfig `json:"thinkingConfig,omitempty"`
}

type ThinkingConfig struct {
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	IncludeThoughts bool   `json:"includeThoughts,omitempty"`
}

type GeminiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func (e *GeminiError) Error() string {
	bytes, _ := json.Marshal(e)
	return string(bytes) + "\n"
}

type GeminiErrorResponse struct {
	ErrorInfo *GeminiError `json:"error,omitempty"`
}

func (e *GeminiErrorResponse) Error() string {
	bytes, _ := json.Marshal(e)
	return string(bytes) + "\n"
}

type GeminiChatResponse struct {
	Candidates     []GeminiChatCandidate     `json:"candidates"`
	PromptFeedback *GeminiChatPromptFeedback `json:"promptFeedback,omitempty"`
	UsageMetadata  *GeminiUsageMetadata      `json:"usageMetadata,omitempty"`
	ModelVersion   string                    `json:"modelVersion,omitempty"`
	Model          string                    `json:"model,omitempty"`
	ResponseId     string                    `json:"responseId,omitempty"`
	GeminiErrorResponse

	rawProviderJSON        []byte
	replayProviderRawJSON  bool
	captureProviderRawJSON bool
}

func (r *GeminiChatResponse) SetProviderRawJSON(raw []byte) {
	if r != nil {
		r.rawProviderJSON = append(r.rawProviderJSON[:0], raw...)
	}
}

func (r *GeminiChatResponse) ProviderRawJSON() []byte {
	if r == nil {
		return nil
	}
	return append([]byte(nil), r.rawProviderJSON...)
}

func (r *GeminiChatResponse) EnableProviderRawJSONCapture() {
	if r != nil {
		r.captureProviderRawJSON = true
	}
}

func (r *GeminiChatResponse) CaptureProviderRawJSON() bool {
	return r != nil && r.captureProviderRawJSON
}

func (r *GeminiChatResponse) EnableProviderRawJSONReplay() {
	if r != nil {
		r.replayProviderRawJSON = true
	}
}

func (r *GeminiChatResponse) ReplayProviderRawJSON() []byte {
	if r == nil || !r.replayProviderRawJSON {
		return nil
	}
	return r.ProviderRawJSON()
}

type GeminiUsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	ToolUsePromptTokenCount int `json:"toolUsePromptTokenCount,omitempty"`

	PromptTokensDetails        []GeminiUsageMetadataDetails `json:"promptTokensDetails,omitempty"`
	CandidatesTokensDetails    []GeminiUsageMetadataDetails `json:"candidatesTokensDetails,omitempty"`
	CacheTokensDetails         []GeminiUsageMetadataDetails `json:"cacheTokensDetails,omitempty"`
	ToolUsePromptTokensDetails []GeminiUsageMetadataDetails `json:"toolUsePromptTokensDetails,omitempty"`
	ServiceTier                string                       `json:"serviceTier,omitempty"`

	promptTokenCountPresent        bool
	candidatesTokenCountPresent    bool
	totalTokenCountPresent         bool
	cachedContentPresent           bool
	toolUsePromptTokenCountPresent bool
	invalidTokenCountField         bool
}

func (u *GeminiUsageMetadata) UnmarshalJSON(data []byte) error {
	type usageAlias GeminiUsageMetadata
	var decoded usageAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*u = GeminiUsageMetadata(decoded)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err == nil {
		for _, key := range []string{
			"promptTokenCount",
			"candidatesTokenCount",
			"totalTokenCount",
			"cachedContentTokenCount",
			"thoughtsTokenCount",
			"toolUsePromptTokenCount",
		} {
			if raw, exists := fields[key]; exists && !geminiUsageIntegerPresent(raw) {
				u.invalidTokenCountField = true
			}
		}
		for _, key := range []string{"promptTokensDetails", "candidatesTokensDetails", "cacheTokensDetails", "toolUsePromptTokensDetails"} {
			if raw, exists := fields[key]; exists && !geminiUsageDetailsValid(raw) {
				u.invalidTokenCountField = true
			}
		}
		u.promptTokenCountPresent = geminiUsageIntegerPresent(fields["promptTokenCount"])
		u.candidatesTokenCountPresent = geminiUsageIntegerPresent(fields["candidatesTokenCount"])
		u.totalTokenCountPresent = geminiUsageIntegerPresent(fields["totalTokenCount"])
		u.cachedContentPresent = geminiUsageIntegerPresent(fields["cachedContentTokenCount"])
		u.toolUsePromptTokenCountPresent = geminiUsageIntegerPresent(fields["toolUsePromptTokenCount"])
	}
	return nil
}

func geminiUsageIntegerPresent(raw json.RawMessage) bool {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var value int
	return json.Unmarshal(raw, &value) == nil
}

func geminiUsageDetailsValid(raw json.RawMessage) bool {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var details []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &details); err != nil {
		return false
	}
	for _, detail := range details {
		if detail == nil {
			return false
		}
		value, exists := detail["tokenCount"]
		if exists && !geminiUsageIntegerPresent(value) {
			return false
		}
	}
	return true
}

type GeminiUsageMetadataDetails struct {
	Modality   string `json:"modality"`
	TokenCount int    `json:"tokenCount"`
}

type GeminiChatCandidate struct {
	Content               GeminiChatContent        `json:"content"`
	FinishReason          *string                  `json:"finishReason,omitempty"`
	Index                 int64                    `json:"index"`
	SafetyRatings         []GeminiChatSafetyRating `json:"safetyRatings"`
	CitationMetadata      any                      `json:"citationMetadata,omitempty"`
	TokenCount            int                      `json:"tokenCount,omitempty"`
	GroundingAttributions []any                    `json:"groundingAttributions,omitempty"`
	GroundingMetadata     *GeminiGroundingMetadata `json:"groundingMetadata,omitempty"`
	AvgLogprobs           any                      `json:"avgLogprobs,omitempty"`
}

type GeminiChatSafetyRating struct {
	Category    string `json:"category"`
	Probability string `json:"probability"`
}

type GeminiChatPromptFeedback struct {
	BlockReason   string                   `json:"blockReason"`
	SafetyRatings []GeminiChatSafetyRating `json:"safetyRatings"`
}

func (f *GeminiChatPromptFeedback) blocked() bool {
	if f == nil {
		return false
	}
	reason := strings.TrimSpace(f.BlockReason)
	return reason != "" && reason != "BLOCK_REASON_UNSPECIFIED"
}

// NormalizeAssistantImageHistory 只识别项目公开的 assistant 图片表示，将标记
// 转成标准 image_url part，交给现有媒体准备校验 data URI 或安全物化远程 URL。
// 普通用户文本和相似 Markdown 不会被改写。
func NormalizeAssistantImageHistory(request *types.ChatCompletionRequest) error {
	if request == nil {
		return nil
	}
	for messageIndex := range request.Messages {
		message := &request.Messages[messageIndex]
		if message.Role != types.ChatMessageRoleAssistant || len(message.Image) == 0 {
			continue
		}

		parts := message.ParseContent()
		markerCount := 0
		for _, part := range parts {
			if part.Type == types.ContentTypeText {
				markerCount += strings.Count(part.Text, GeminiImageSymbol)
			}
		}
		if markerCount == 0 {
			// 已规范化的消息可能再次经过准备；显式 image_url 已位于安全边界。
			for _, part := range parts {
				if part.Type == types.ContentTypeImageURL && part.ImageURL != nil {
					markerCount++
				}
			}
			if markerCount > 0 {
				continue
			}
			return fmt.Errorf("messages[%d] assistant image requires %q marker", messageIndex, GeminiImageSymbol)
		}
		if markerCount != len(message.Image) {
			return fmt.Errorf("messages[%d] assistant image marker count %d does not match image count %d", messageIndex, markerCount, len(message.Image))
		}

		imageIndex := 0
		rewritten := make([]types.ChatMessagePart, 0, len(parts)+len(message.Image))
		for _, part := range parts {
			if part.Type != types.ContentTypeText || !strings.Contains(part.Text, GeminiImageSymbol) {
				rewritten = append(rewritten, part)
				continue
			}
			expanded, consumed, err := expandAssistantImageMarkers(part.Text, message.Image[imageIndex:])
			if err != nil {
				return fmt.Errorf("messages[%d] assistant image: %w", messageIndex, err)
			}
			if consumed > len(message.Image)-imageIndex {
				return fmt.Errorf("messages[%d] assistant image has too many markers", messageIndex)
			}
			rewritten = append(rewritten, expanded...)
			imageIndex += consumed
		}
		if imageIndex != len(message.Image) {
			return fmt.Errorf("messages[%d] assistant image marker count does not match image count", messageIndex)
		}
		message.Content = rewritten
	}
	return nil
}

func expandAssistantImageMarkers(text string, images []types.MultimediaData) ([]types.ChatMessagePart, int, error) {
	parts := make([]types.ChatMessagePart, 0, 2)
	consumed := 0
	for {
		markerPos := strings.Index(text, GeminiImageSymbol)
		if markerPos < 0 {
			if text != "" {
				parts = append(parts, types.ChatMessagePart{Type: types.ContentTypeText, Text: text})
			}
			return parts, consumed, nil
		}
		if markerPos > 0 {
			parts = append(parts, types.ChatMessagePart{Type: types.ContentTypeText, Text: text[:markerPos]})
		}
		remainder := text[markerPos+len(GeminiImageSymbol):]
		if !strings.HasPrefix(remainder, "(") {
			return nil, consumed, fmt.Errorf("marker must be followed by a media URL")
		}
		closePos := strings.IndexByte(remainder[1:], ')')
		if closePos < 0 {
			return nil, consumed, fmt.Errorf("marker media URL is not closed")
		}
		closePos++
		mediaURL := strings.TrimSpace(remainder[1:closePos])
		if mediaURL == "" {
			return nil, consumed, fmt.Errorf("marker media URL is empty")
		}
		if consumed >= len(images) {
			return nil, consumed, fmt.Errorf("marker count exceeds image count")
		}
		mediaURL, err := assistantImageMediaURL(images[consumed], mediaURL)
		if err != nil {
			return nil, consumed, err
		}
		parts = append(parts, types.ChatMessagePart{
			Type:     types.ContentTypeImageURL,
			ImageURL: &types.ChatMessageImageURL{URL: mediaURL},
		})
		consumed++
		text = remainder[closePos+1:]
	}
}

func assistantImageMediaURL(image types.MultimediaData, mediaURL string) (string, error) {
	rawData := strings.TrimSpace(image.Data)
	if rawData == "" {
		return "", fmt.Errorf("image data is empty")
	}
	var body []byte
	if strings.HasPrefix(strings.ToLower(rawData), "data:") {
		_, decoded, err := base.DecodeChatMediaDataURI(rawData)
		if err != nil {
			return "", fmt.Errorf("image data URI is invalid: %w", err)
		}
		body = decoded
	} else {
		decoded, err := base.DecodeBase64Bounded(rawData, base.MaxChatRemoteMediaItemBytes)
		if err != nil {
			if errors.Is(err, base.ErrBase64PayloadTooLarge) {
				return "", fmt.Errorf("image data exceeds %d bytes", base.MaxChatRemoteMediaItemBytes)
			}
			return "", fmt.Errorf("image data is not valid base64")
		}
		body = decoded
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaURL)), "data:") {
		_, markerBody, err := base.DecodeChatMediaDataURI(mediaURL)
		if err != nil {
			return "", fmt.Errorf("marker data URI is invalid: %w", err)
		}
		if !bytes.Equal(markerBody, body) {
			return "", fmt.Errorf("image data does not match marker data URI")
		}
	}
	if mediaURL == geminiImageUploadError {
		// 图床失败不改变已生成的图片；内联数据仍经过共享 MIME 和资源限额检查。
		mediaURL = "data:" + http.DetectContentType(body) + ";base64," + base64.StdEncoding.EncodeToString(body)
	}
	return mediaURL, nil
}

// NormalizeChatRemoteMedia 实现共享媒体准备前的可选 hook。OpenAI 兼容 Gemini
// 端点拥有不同的 URL 合同，因此保留原有直通行为。
func (p *GeminiProvider) NormalizeChatRemoteMedia(request *types.ChatCompletionRequest) error {
	if p == nil || p.UseOpenaiAPI {
		return nil
	}
	return NormalizeAssistantImageHistory(request)
}

func geminiToolID(id string) json.RawMessage {
	if id == "" {
		return nil
	}
	raw, _ := json.Marshal(id)
	return raw
}

type chatToolHistory map[string]string

// 准入和转换都只用先前的调用补全结果中缺失的函数名。
func (names chatToolHistory) resolve(message types.ChatCompletionMessage) (calls []*types.ChatCompletionToolCalls, resultName string, err error) {
	isResult := message.Role == types.ChatMessageRoleFunction || message.Role == types.ChatMessageRoleTool
	if message.IsSystemRole() || isResult {
		// 指令和工具结果都投影为单个字符串，不能保留图文顺序。
		for _, part := range message.ParseContent() {
			if strings.TrimSpace(part.Type) == types.ContentTypeImageURL {
				return nil, "", &base.RequestCapabilityError{Param: "messages", Message: "Gemini Chat cannot represent image_url in a " + message.Role + " message"}
			}
		}
	}
	if message.IsSystemRole() {
		return nil, "", nil
	}
	calls = message.ToolCalls
	if len(calls) == 0 && message.FunctionCall != nil {
		// 旧式 function_call 没有调用 ID。
		calls = []*types.ChatCompletionToolCalls{{Function: message.FunctionCall}}
	}
	for _, tool := range calls {
		args := geminiToolArgs(tool.Function.Arguments)
		if !strings.HasPrefix(strings.TrimSpace(args), "{") || !json.Valid([]byte(args)) {
			return nil, "", &base.RequestCapabilityError{Param: "messages", Message: "Gemini function arguments must be a JSON object"}
		}
		if tool.Id != "" {
			names[tool.Id] = tool.Function.Name
		}
	}
	if len(calls) == 0 && isResult {
		resultName = names[message.ToolCallID]
		if message.Name != nil && *message.Name != "" {
			resultName = *message.Name
		}
		if resultName == "" {
			return nil, "", &base.RequestCapabilityError{Param: "messages", Message: "Gemini tool result requires a name or matching tool_call_id"}
		}
	}
	return calls, resultName, nil
}

func OpenAIToGeminiChatContent(openaiContents []types.ChatCompletionMessage) ([]GeminiChatContent, string, *types.OpenAIErrorWithStatusCode) {
	contents := make([]GeminiChatContent, 0)
	var systemContent []string
	history := make(chatToolHistory)

	for _, openaiContent := range openaiContents {
		calls, name, err := history.resolve(openaiContent)
		if err != nil {
			return nil, "", common.StringErrorWrapperLocal(err.Error(), "unsupported_capability", http.StatusBadRequest)
		}
		if openaiContent.IsSystemRole() {
			systemContent = append(systemContent, openaiContent.StringContent())
			continue
		}
		if name != "" {
			functionPart := GeminiPart{
				FunctionResponse: &GeminiFunctionResponse{
					ID:   geminiToolID(openaiContent.ToolCallID),
					Name: name,
					Response: GeminiFunctionResponseContent{
						Name:    name,
						Content: openaiContent.StringContent(),
					},
				},
			}

			if len(contents) > 0 && contents[len(contents)-1].Role == "function" {
				contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, functionPart)
			} else {
				contents = append(contents, GeminiChatContent{
					Role:  "function",
					Parts: []GeminiPart{functionPart},
				})
			}

			continue
		}

		content := GeminiChatContent{Role: ConvertRole(openaiContent.Role)}
		for _, openaiPart := range openaiContent.ParseContent() {
			switch strings.TrimSpace(openaiPart.Type) {
			case types.ContentTypeText:
				if openaiPart.Text != "" {
					content.Parts = append(content.Parts, GeminiPart{Text: openaiPart.Text})
				}
			case types.ContentTypeImageURL:
				if openaiPart.ImageURL == nil {
					return nil, "", common.StringErrorWrapperLocal("image_url is required", "image_url_invalid", http.StatusBadRequest)
				}
				mimeType, body, err := base.DecodeChatMediaDataURI(openaiPart.ImageURL.URL)
				if err != nil {
					return nil, "", common.ErrorWrapperLocal(err, "image_url_invalid", http.StatusBadRequest)
				}
				content.Parts = append(content.Parts, GeminiPart{
					InlineData: &GeminiInlineData{
						MimeType: mimeType,
						Data:     base64.StdEncoding.EncodeToString(body),
					},
				})
			}
		}
		for _, tool := range calls {
			content.Parts = append(content.Parts, GeminiPart{FunctionCall: &GeminiFunctionCall{
				ID:   geminiToolID(tool.Id),
				Name: tool.Function.Name,
				Args: json.RawMessage(geminiToolArgs(tool.Function.Arguments)),
			}})
		}
		contents = append(contents, content)
	}

	return contents, strings.Join(systemContent, "\n"), nil
}

type ModelListResponse struct {
	Models []ModelDetails `json:"models"`
}

type ModelDetails struct {
	Name                       string   `json:"name"`
	DisplayName                string   `json:"displayName"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
}

type GeminiErrorWithStatusCode struct {
	GeminiErrorResponse
	StatusCode int  `json:"status_code"`
	LocalError bool `json:"-"`
}

func (e *GeminiErrorWithStatusCode) ToOpenAiError() *types.OpenAIErrorWithStatusCode {
	return &types.OpenAIErrorWithStatusCode{
		StatusCode: e.StatusCode,
		OpenAIError: types.OpenAIError{
			Code:    e.ErrorInfo.Code,
			Type:    e.ErrorInfo.Status,
			Message: e.ErrorInfo.Message,
		},
		LocalError: e.LocalError,
	}
}

type GeminiErrors []*GeminiErrorResponse

func (e *GeminiErrors) Error() *GeminiErrorResponse {
	return (*e)[0]
}

type GeminiImageRequest struct {
	Instances  []GeminiImageInstance `json:"instances"`
	Parameters GeminiImageParameters `json:"parameters"`
}

type GeminiImageInstance struct {
	Prompt string `json:"prompt"`
}

type GeminiImageParameters struct {
	PersonGeneration string `json:"personGeneration,omitempty"`
	AspectRatio      string `json:"aspectRatio,omitempty"`
	SampleCount      int    `json:"sampleCount,omitempty"`
}

type GeminiImageResponse struct {
	Predictions []GeminiImagePrediction `json:"predictions"`
}

type GeminiImagePrediction struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	MimeType           string `json:"mimeType"`
	RaiFilteredReason  string `json:"raiFilteredReason,omitempty"`
	SafetyAttributes   any    `json:"safetyAttributes,omitempty"`
}

func isEmptyOrOnlyNewlines(s string) bool {
	trimmed := strings.TrimSpace(s)
	return trimmed == ""
}

type GeminiGroundingMetadata struct {
	GroundingChunks  []GeminiGroundingChunk `json:"groundingChunks,omitempty"`
	WebSearchQueries []string               `json:"webSearchQueries,omitempty"`
}

type GeminiGroundingChunk struct {
	Web *GeminiGroundingChunkWeb `json:"web,omitempty"`
}

type GeminiGroundingChunkWeb struct {
	Uri   string `json:"uri,omitempty"`
	Title string `json:"title,omitempty"`
}

// checks if googleSearch tool has "show" parameter
func showGoogleSearchMeta(request *types.ChatCompletionRequest) bool {
	functions := request.GetFunctions()
	if functions == nil {
		return false
	}

	for _, function := range functions {
		if function.Name == "googleSearch" && function.Parameters != nil {
			if paramStr, ok := function.Parameters.(string); ok && paramStr == "show" {
				return true
			}
		}
	}

	return false
}

// formats grounding metadata as markdown citation
func formatGroundingMetadataAsMarkdown(metadata *GeminiGroundingMetadata) string {
	if metadata == nil || len(metadata.GroundingChunks) == 0 {
		return ""
	}
	var result strings.Builder
	// Add search queries
	if len(metadata.WebSearchQueries) > 0 {
		result.WriteString("> Searched ")
		for i, query := range metadata.WebSearchQueries {
			if i > 0 {
				result.WriteString(" and ")
			}
			result.WriteString(fmt.Sprintf(`"%s"`, query))
		}
		result.WriteString("\n")
	}
	// Add grounding chunks as numbered list
	linkCount := 0
	for _, chunk := range metadata.GroundingChunks {
		if chunk.Web != nil && chunk.Web.Uri != "" {
			linkCount++
			title := chunk.Web.Title
			if title == "" {
				title = chunk.Web.Uri
			}
			result.WriteString(fmt.Sprintf("> %d. [%s](%s)\n", linkCount, title, chunk.Web.Uri))
		}
	}
	return result.String()
}
