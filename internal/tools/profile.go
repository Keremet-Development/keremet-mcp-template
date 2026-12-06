package tools

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

func (t *Tools) registerProfile(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "whoami",
		Title: "Текущий сотрудник",
		Description: "Кто задаёт вопрос: ФИО, подразделение, роли человека в системе «Пример». " +
			"Вызывай, когда в вопросе есть «я», «мой», «мне» и нужно знать, кто это, " +
			"или чтобы подставить человека в фильтр другого инструмента. Аргументов нет.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, t.whoami)
}

type whoamiInput struct{}

type whoamiOutput struct {
	ID    string         `json:"id,omitempty"`
	Name  string         `json:"name,omitempty"`
	Roles []string       `json:"roles,omitempty"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// whoami отдаёт человека, которого вход уже проверил: повторно в систему не ходим.
func (t *Tools) whoami(ctx context.Context, _ *mcp.CallToolRequest, _ whoamiInput) (*mcp.CallToolResult, whoamiOutput, error) {
	u := caller.From(ctx).User
	if u == nil {
		return nil, whoamiOutput{}, errors.New("сервер работает без входа человека: профиль неизвестен")
	}
	out := whoamiOutput{ID: u.ID, Name: u.Name, Roles: u.Roles, Attrs: u.Attrs}
	if u.ID == u.Subject {
		out.ID = "" // id — это sub токена (ПИН): личные данные, модели не нужен
	}
	return nil, out, nil
}
