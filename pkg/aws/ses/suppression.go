package ses

import (
	"net/mail"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// suppressedDestination is an address on the account's suppression list.
type suppressedDestination struct {
	EmailAddress   string
	Reason         string
	LastUpdateTime protocol.Time
}

var suppressionReasons = []string{"BOUNCE", "COMPLAINT"}

func suppressionError(format string, args ...any) error {
	return protocol.Errorf(400, "BadRequestException", format, args...)
}

func validReasons(value any) ([]string, error) {
	var reasons []string
	if err := convert(value, &reasons); err != nil {
		return nil, suppressionError("SuppressedReasons must be a list of BOUNCE or COMPLAINT.")
	}
	for _, reason := range reasons {
		if !slices.Contains(suppressionReasons, reason) {
			return nil, suppressionError("Invalid suppression reason %s. Use BOUNCE or COMPLAINT.", reason)
		}
	}
	return reasons, nil
}

func (s *Service) registerRESTSuppression() {
	restOp(s, "PutSuppressedDestination", func(d dataStore, in, _ document) error {
		address := stringField(in, "EmailAddress")
		if _, err := mail.ParseAddress(address); err != nil {
			return suppressionError("Invalid email address: %s", address)
		}
		reasons, err := validReasons([]string{stringField(in, "Reason")})
		if err != nil {
			return err
		}
		return d.put("suppressed destination", strings.ToLower(address),
			suppressedDestination{EmailAddress: address, Reason: reasons[0], LastUpdateTime: protocol.At(s.now())})
	})
	restOp(s, "GetSuppressedDestination", func(d dataStore, in, out document) error {
		address := stringField(in, "EmailAddress")
		var entry suppressedDestination
		if err := require(d, "suppressed destination", strings.ToLower(address), &entry, missingREST); err != nil {
			return err
		}
		out["SuppressedDestination"] = document{"EmailAddress": entry.EmailAddress, "Reason": entry.Reason,
			"LastUpdateTime": entry.LastUpdateTime}
		return nil
	})
	restOp(s, "DeleteSuppressedDestination", func(d dataStore, in, _ document) error {
		address := strings.ToLower(stringField(in, "EmailAddress"))
		var entry suppressedDestination
		if err := require(d, "suppressed destination", address, &entry, missingREST); err != nil {
			return err
		}
		return d.delete("suppressed destination", address)
	})
	restOp(s, "ListSuppressedDestinations", func(d dataStore, in, out document) error {
		entries, err := list[suppressedDestination](d, "suppressed destination")
		if err != nil {
			return err
		}
		var wanted []string
		if err := convert(in["Reason"], &wanted); err != nil {
			wanted = []string{stringField(in, "Reason")}
		}
		items := make([]document, 0, len(entries))
		for _, entry := range entries {
			if len(wanted) > 0 && wanted[0] != "" && !slices.Contains(wanted, entry.Reason) {
				continue
			}
			items = append(items, document{"EmailAddress": entry.EmailAddress, "Reason": entry.Reason, "LastUpdateTime": entry.LastUpdateTime})
		}
		return paginateREST(items, in, out, "SuppressedDestinationSummaries")
	})
	restOp(s, "PutAccountSuppressionAttributes", func(d dataStore, in, _ document) error {
		reasons, err := validReasons(in["SuppressedReasons"])
		if err != nil {
			return err
		}
		return d.put("account", "suppression", document{"SuppressedReasons": reasons})
	})
}
