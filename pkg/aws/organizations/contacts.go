package organizations

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/mail"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type contact struct {
	AlternateContactType, EmailAddress, Name, PhoneNumber, Title string
}

type contactInput struct {
	AccountId string `json:",omitempty"`
	contact
}

func (s *Service) Contacts() (*protocol.Table, http.Handler) {
	table := protocol.NewTable("account")
	mux := http.NewServeMux()
	for path, name := range map[string]string{
		"/putAlternateContact":    "PutAlternateContact",
		"/getAlternateContact":    "GetAlternateContact",
		"/deleteAlternateContact": "DeleteAlternateContact",
	} {
		protocol.Register(table, name, func(ctx context.Context, in *contactInput) (*object, error) {
			id := in.AccountId
			caller := protocol.CallerFrom(ctx).Account
			s.mu.Lock()
			defer s.mu.Unlock()
			var out object
			var err error
			switch in.AlternateContactType {
			case "BILLING", "OPERATIONS", "SECURITY":
			default:
				return nil, protocol.Errorf(400, "ValidationException", "The alternate contact type is invalid.")
			}
			if id == "" {
				id = caller
			} else {
				st, err := s.read(ctx)
				if err != nil {
					return nil, err
				}
				_, trusted := st.Services["account.amazonaws.com"]
				_, delegated := st.Delegates[caller]["account.amazonaws.com"]
				if st.Organization == nil || st.Accounts[id] == nil || !trusted || (caller != st.Organization.MasterAccountId && !delegated) {
					return nil, protocol.Errorf(403, "AccessDeniedException", "You don't have permissions to access this resource.")
				}
			}
			kind := in.AlternateContactType
			switch name {
			case "PutAlternateContact":
				email, e := mail.ParseAddress(in.EmailAddress)
				if e != nil || email.Address != in.EmailAddress || in.Name == "" || in.PhoneNumber == "" || in.Title == "" {
					return nil, protocol.Errorf(400, "ValidationException", "The alternate contact is invalid.")
				}
				_, err = s.db.ExecContext(ctx, `INSERT INTO alternate_contacts VALUES (?,?,?,?,?,?)
					ON CONFLICT(account,type) DO UPDATE SET email=excluded.email,name=excluded.name,phone=excluded.phone,title=excluded.title`,
					id, kind, in.EmailAddress, in.Name, in.PhoneNumber, in.Title)
			case "DeleteAlternateContact":
				var result sql.Result
				result, err = s.db.ExecContext(ctx, "DELETE FROM alternate_contacts WHERE account=? AND type=?", id, kind)
				if err == nil {
					n, e := result.RowsAffected()
					err = e
					if n == 0 && err == nil {
						err = protocol.NotFound("ResourceNotFoundException", "The alternate contact does not exist.")
					}
				}
			case "GetAlternateContact":
				c := contact{AlternateContactType: kind}
				err = s.db.QueryRowContext(ctx, "SELECT email,name,phone,title FROM alternate_contacts WHERE account=? AND type=?", id, kind).
					Scan(&c.EmailAddress, &c.Name, &c.PhoneNumber, &c.Title)
				if err == sql.ErrNoRows {
					err = protocol.NotFound("ResourceNotFoundException", "The alternate contact does not exist.")
				}
				out = object{"AlternateContact": c}
			}
			if out == nil {
				out = object{}
			}
			return &out, err
		})
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				protocol.WriteJSONError(w, "application/json", protocol.Errorf(400, "ValidationException", "The request body is invalid."))
				return
			}
			result, err := table.CallJSON(r.Context(), name, body)
			if err != nil {
				protocol.WriteJSONError(w, "application/json", protocol.AsError(err))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-amzn-requestid", protocol.RequestID())
			w.Write(result)
		})
	}
	return table, mux
}
