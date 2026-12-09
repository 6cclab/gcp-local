package console

import (
	"net/http"
	"sort"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/console"
)

func (c *Console) serveMessages(w http.ResponseWriter, r *http.Request, scope Scope) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		filter := awslocal.MessageFilter{Service: q.Get("service"), Kind: q.Get("kind"), To: q.Get("to")}
		out := []awslocal.OutboxMessage{}
		for _, box := range c.Outboxes {
			messages, err := box.Messages(ctx, scope.Account, scope.Region, filter)
			if err != nil {
				console.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			out = append(out, messages...)
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
		console.WriteJSON(w, out)
	case http.MethodDelete:
		for _, box := range c.Outboxes {
			if err := box.ClearMessages(ctx, scope.Account, scope.Region); err != nil {
				console.WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		console.WriteError(w, http.StatusMethodNotAllowed, "Use GET or DELETE for messages.")
	}
}
