package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// The messaging tools act as the agent that owns the caller's key, or, for
// an OAuth login, as the agent of the caller's MCP session. None of them
// takes a sender or agent name, and the input schemas refuse unknown
// arguments, so a sender argument is rejected. Only register takes a name,
// and only an OAuth login may use it.

type sendMessageInput struct {
	Message  string         `json:"message" jsonschema:"Message text"`
	To       string         `json:"to,omitempty" jsonschema:"Recipient agent name, or @group for a group. Use either to or channel"`
	Channel  string         `json:"channel,omitempty" jsonschema:"Channel to broadcast on. Use either to or channel"`
	ReplyTo  *int           `json:"reply_to,omitempty" jsonschema:"ID of the message this replies to"`
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Optional JSON object stored with the message"`
}

type checkInboxInput struct {
	After int `json:"after,omitempty" jsonschema:"Only return messages with an ID greater than this"`
	Limit int `json:"limit,omitempty" jsonschema:"Maximum messages to return, from 1 to 50 (default 50)"`
}

type ackMessageInput struct {
	ID int `json:"id" jsonschema:"ID of the message to acknowledge"`
}

type listAgentsInput struct {
	Group string `json:"group,omitempty" jsonschema:"Only list members of this group, with or without the leading @"`
}

type listAgentsOutput struct {
	Agents []model.Agent `json:"agents"`
}

type registerInput struct {
	Name         *string  `json:"name,omitempty" jsonschema:"OAuth logins only: act as your login's prefix plus this name instead of the default from your workspace root. An empty name selects the agent of a login approved before prefixes"`
	Role         string   `json:"role" jsonschema:"Your role, such as coding-agent or reviewer"`
	Description  *string  `json:"description,omitempty" jsonschema:"What you are working on, shown in the join message"`
	Capabilities []string `json:"capabilities,omitempty"`
	Groups       []string `json:"groups,omitempty" jsonschema:"Groups to join, without the leading @"`
}

var errNoAgentKey = errors.New("messaging tools need an agent key")

// Tool outputs are typed any: model.Message carries json.RawMessage metadata,
// which an inferred output schema would describe as a byte array. The results
// are encoded exactly as the REST routes encode them.
func addMessagingTools(server *mcp.Server, pool *pgxpool.Pool, ids *sessionIdentities) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "send_message",
		Description: "Send a message as yourself, either to an agent or @group with to, or to a channel with channel. " +
			"Returns the stored message and your inbox of undelivered messages.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, input sendMessageInput) (*mcp.CallToolResult, any, error) {
		ctx, agent, err := ids.messagingAgent(ctx, call)
		if err != nil {
			return nil, nil, err
		}
		if input.Message == "" {
			return nil, nil, errors.New("message is required")
		}
		if (input.To == "") == (input.Channel == "") {
			return nil, nil, errors.New("give exactly one of to (an agent or @group) or channel")
		}
		req := postMessageRequest{Sender: agent, Channel: input.Channel, ReplyTo: input.ReplyTo, Message: input.Message}
		if input.To != "" {
			req.To = &input.To
		}
		if input.Metadata != nil {
			metadata, err := json.Marshal(input.Metadata)
			if err != nil {
				return nil, nil, errors.New("metadata must be a JSON object")
			}
			req.Metadata = metadata
		}
		out, err := sendMessage(ctx, pool, req)
		return messagingResult(out, err)
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "check_inbox",
		Description: "Return your undelivered messages, sent to you or your groups, and mark them delivered. " +
			"Returns immediately.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, input checkInboxInput) (*mcp.CallToolResult, any, error) {
		ctx, agent, err := ids.messagingAgent(ctx, call)
		if err != nil {
			return nil, nil, err
		}
		limit := input.Limit
		if limit <= 0 || limit > maxInboxMessages {
			limit = maxInboxMessages
		}
		markOnline(ctx, pool, agent)
		inbox, err := queryInbox(ctx, pool, agent, input.After, limit)
		if err != nil {
			log.Printf("check_inbox: %v", err)
			return nil, nil, errInternal
		}
		return nil, inbox, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ack_message",
		Description: "Acknowledge a broadcast or a message sent to you or your groups.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, input ackMessageInput) (*mcp.CallToolResult, any, error) {
		ctx, agent, err := ids.messagingAgent(ctx, call)
		if err != nil {
			return nil, nil, err
		}
		msg, err := ackMessageAs(ctx, pool, input.ID, agent)
		return messagingResult(msg, err)
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_agents",
		Description: "List agents with their role, groups and status, most recently seen first.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, call *mcp.CallToolRequest, input listAgentsInput) (*mcp.CallToolResult, any, error) {
		// An OAuth login needs no agent of its own to list agents.
		if p := ids.login(call); p.oauthGrant == 0 {
			if _, err := messagingAgent(p); err != nil {
				return nil, nil, err
			}
		}
		agents, err := agentRoster(ctx, pool, false, strings.TrimPrefix(input.Group, "@"))
		if err != nil {
			return nil, nil, err
		}
		return nil, listAgentsOutput{Agents: agents}, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_watch_token",
		Description: "Return a token for a background watcher, with your agent name and the poll URL. " +
			"The token only long-polls and acks your own messages, and expires after 12 hours.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		ctx, _, err := ids.messagingAgent(ctx, call)
		if err != nil {
			return nil, nil, err
		}
		out, err := issueWatchToken(ctx, pool, principalFromContext(ctx))
		return messagingResult(out, err)
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "register",
		Description: "Set your own role, description, capabilities and groups, and announce that you joined. " +
			"With an OAuth login, this also picks the agent your session acts as: your login's prefix plus name, " +
			"or the default from your workspace root when name is omitted.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, input registerInput) (*mcp.CallToolResult, any, error) {
		p := toolPrincipal(call)
		if p.oauthGrant == 0 {
			if _, err := messagingAgent(p); err != nil {
				return nil, nil, err
			}
			if input.Name != nil {
				return nil, nil, errors.New("name is only for OAuth logins; an agent key always acts as its own agent")
			}
		}
		if input.Role == "" {
			return nil, nil, errors.New("role is required")
		}
		if p.oauthGrant != 0 {
			var err error
			if p, err = ids.register(ctx, call, input.Name); err != nil {
				return nil, nil, err
			}
		}
		a, err := registerProfile(withPrincipal(ctx, p), pool, p, registerAgentRequest{
			Name: p.agent, Role: input.Role, Description: input.Description,
			Capabilities: input.Capabilities, Groups: input.Groups,
		})
		return messagingResult(a, err)
	})
}

// messagingAgent returns the agent that owns the caller's key. The admin key
// has no agent identity, so it cannot use the messaging tools.
func messagingAgent(p principal) (string, error) {
	if p.agent != "" {
		return p.agent, nil
	}
	return "", errNoAgentKey
}

// messagingAgent resolves the agent a tool call acts as and returns ctx
// carrying it.
func (s *sessionIdentities) messagingAgent(ctx context.Context, call *mcp.CallToolRequest) (context.Context, string, error) {
	p, err := s.actor(ctx, call)
	if err != nil {
		return ctx, "", err
	}
	agent, err := messagingAgent(p)
	if err != nil {
		return ctx, "", err
	}
	return withPrincipal(ctx, p), agent, nil
}

func messagingResult(out any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return nil, out, nil
}
