package legacy

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

// Bedrock is a Model on Amazon Bedrock's Converse API, with the AWS
// credentials of the environment. The model must support tool use (Claude,
// Llama 3.1 and later, Mistral Large, Amazon Nova...): the answer comes as
// the input of the one tool it is given.
type Bedrock struct {
	Client *bedrockruntime.Client
	// Model is a model ID or an inference profile, such as
	// meta.llama3-3-70b-instruct-v1:0.
	Model string
	// MaxTokens caps the answer; 0 leaves the model's default (models'
	// caps differ, and Bedrock refuses a request asking for more).
	MaxTokens int
}

func (b *Bedrock) Answer(ctx context.Context, req Request, out any) error {
	resp, err := b.Client.Converse(ctx, &bedrockruntime.ConverseInput{
		ModelId: aws.String(b.Model),
		System:  []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: req.System}},
		Messages: []types.Message{{Role: types.ConversationRoleUser, Content: []types.ContentBlock{
			&types.ContentBlockMemberText{Value: req.Prompt + "\n\nAnswer by calling the " + req.Name + " tool once."},
		}}},
		ToolConfig: &types.ToolConfiguration{Tools: []types.Tool{&types.ToolMemberToolSpec{Value: types.ToolSpecification{
			Name:        aws.String(req.Name),
			Description: aws.String(req.Description),
			InputSchema: &types.ToolInputSchemaMemberJson{Value: document.NewLazyDocument(req.Schema)},
		}}}},
		InferenceConfig: b.inference(),
	})
	if err != nil {
		return fmt.Errorf("%s: %w", b.Model, err)
	}
	switch resp.StopReason {
	case types.StopReasonGuardrailIntervened, types.StopReasonContentFiltered:
		return fmt.Errorf("%s declined: %s", b.Model, resp.StopReason)
	case types.StopReasonMaxTokens:
		return fmt.Errorf("%s ran out of output tokens before finishing %s", b.Model, req.Name)
	}
	msg, ok := resp.Output.(*types.ConverseOutputMemberMessage)
	if !ok {
		return fmt.Errorf("%s answered with no message", b.Model)
	}
	for _, c := range msg.Value.Content {
		u, ok := c.(*types.ContentBlockMemberToolUse)
		if !ok || aws.ToString(u.Value.Name) != req.Name {
			continue
		}
		// The document's JSON as sent: decoding it into any would turn its
		// numbers into strings.
		raw, err := u.Value.Input.MarshalSmithyDocument()
		if err != nil {
			return fmt.Errorf("%s: %s: %w", b.Model, req.Name, err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%s: %s is not the JSON asked for: %w", b.Model, req.Name, err)
		}
		return nil
	}
	return fmt.Errorf("%s answered without calling %s (stop reason %s)", b.Model, req.Name, resp.StopReason)
}

func (b *Bedrock) inference() *types.InferenceConfiguration {
	if b.MaxTokens <= 0 {
		return nil
	}
	return &types.InferenceConfiguration{MaxTokens: aws.Int32(int32(b.MaxTokens))}
}
