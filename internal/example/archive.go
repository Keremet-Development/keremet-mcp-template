package example

import (
	"context"
	"net/http"
	"net/url"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

type archiveArgs struct {
	ID string `json:"id" jsonschema:"номер записи"`
}

type itemDTO struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
}

// NewItemArchive — команда «перенести запись в архив».
//
// Права проверяет система: Preview читает запись от имени человека (не видит — 403/404 вернётся как есть),
// Execute шлёт POST с Idempotency-Key = action_id, чтобы повтор при обрыве связи не выполнил действие дважды.
// Версия (updated_at) из Preview уходит в If-Unmodified-Since: изменилась — система ответит 412,
// клиент превратит его в TARGET_CHANGED, и человек подтвердит заново по свежим данным.
func NewItemArchive(sys *system.Client) action.Command {
	get := func(ctx context.Context, c caller.Caller, id string) (*itemDTO, error) {
		var it itemDTO
		if err := sys.Get(ctx, c, "items/"+url.PathEscape(id), nil, &it); err != nil {
			return nil, err
		}
		return &it, nil
	}
	return &action.Typed[archiveArgs]{
		Def: action.Spec{
			Name:  "item_archive",
			Title: "Переносит запись в архив",
			Description: "Перенести запись в архив. Изменяет данные: сначала вернёт, что произойдёт, " +
				"и выполнится только после подтверждения человека.",
		},
		PreviewFn: func(ctx context.Context, c caller.Caller, a archiveArgs) (*action.Preview, error) {
			it, err := get(ctx, c, a.ID)
			if err != nil {
				return nil, err
			}
			if it.Status == "archived" {
				return nil, apierr.New(apierr.FailedPrecondition, apierr.ReasonInvalidValue, "Запись уже в архиве.").WithRetry(false, 0)
			}
			return &action.Preview{
				Summary:  "Перенести в архив запись №" + it.ID + " " + action.Quote(it.Title) + ".",
				Changes:  []action.Change{{Entity: "item", ID: it.ID, Field: "status", From: it.Status, To: "archived"}},
				Affected: 1,
				Versions: map[string]string{it.ID: it.UpdatedAt},
			}, nil
		},
		ExecuteFn: func(ctx context.Context, c caller.Caller, a archiveArgs, versions map[string]string, key string) (any, error) {
			h := http.Header{}
			if v := versions[a.ID]; v != "" {
				h.Set("If-Unmodified-Since", v)
			}
			res, err := sys.Do(ctx, c, upstream.Request{Method: http.MethodPost, Path: "items/" + url.PathEscape(a.ID) + "/archive",
				Header: h, Write: true, IdempotencyKey: key})
			if err != nil {
				return nil, err
			}
			var it itemDTO
			if err := res.JSON(&it); err != nil {
				return nil, err
			}
			return it, nil
		},
	}
}
