package s3

import (
	"database/sql"
	"encoding/xml"
	"io"
	"net/http"
)

const tieringConfigPrefix = "intelligent-tiering/"

type tieringConfig struct {
	XMLName xml.Name `xml:"IntelligentTieringConfiguration"`
	ID      string   `xml:"Id"`
	Status  string   `xml:"Status"`
	Filter  *struct {
		lifecycleFilter
		And *lifecycleFilter
	} `xml:"Filter"`
	Tierings []struct {
		Days       int    `xml:"Days"`
		AccessTier string `xml:"AccessTier"`
	} `xml:"Tiering"`
}

// Access-pattern rules are stored as sent, and applied by tiering.go.

// Configurations round-trip through bucket configuration storage.
func (s *Service) intelligentTiering(w http.ResponseWriter, rq *req) error {
	if _, err := s.ownedBucket(rq); err != nil {
		return err
	}
	id := rq.q.Get("id")
	if id == "" {
		if rq.r.Method == http.MethodGet {
			return s.listIntelligentTiering(w, rq)
		}
		return invalidArgument("An Intelligent-Tiering configuration ID is required.")
	}
	kind := tieringConfigPrefix + id
	switch rq.r.Method {
	case http.MethodGet:
		raw, found, err := s.st.config(rq.ctx, s.st.db, rq.bucket, kind)
		if err != nil {
			return err
		}
		if !found {
			return s3Errorf(404, "NoSuchConfiguration", "The specified configuration does not exist.")
		}
		writeRaw(w, raw)
	case http.MethodPut:
		raw, err := io.ReadAll(io.LimitReader(bodyReader(rq.r), 10<<20))
		if err != nil {
			return err
		}
		var cfg tieringConfig
		if err := xml.Unmarshal(raw, &cfg); err != nil {
			return malformedXML()
		}
		if cfg.ID != id {
			return invalidArgument("The configuration ID must match the id in the request URI.")
		}
		if err := cfg.validate(); err != nil {
			return err
		}
		if err := s.st.setConfig(rq.ctx, s.st.db, rq.bucket, kind, raw); err != nil {
			return err
		}
		w.WriteHeader(200)
	case http.MethodDelete:
		if err := s.st.deleteConfig(rq.ctx, s.st.db, rq.bucket, kind); err != nil {
			return err
		}
		w.WriteHeader(204)
	}
	return nil
}

func (s *Service) listIntelligentTiering(w http.ResponseWriter, rq *req) error {
	token := rq.q.Get("continuation-token")
	type entry struct {
		ID   string `xml:"-"`
		Body string `xml:",innerxml"`
	}
	configs, err := queryRows(rq.ctx, s.st.db, `SELECT substr(kind, ?), body FROM s3_configs
		WHERE bucket = ? AND substr(kind, 1, ?) = ? AND kind > ?
		ORDER BY kind LIMIT 101`, func(rows *sql.Rows) (entry, error) {
		var cfg entry
		var raw []byte
		if err := rows.Scan(&cfg.ID, &raw); err != nil {
			return cfg, err
		}
		err := xml.Unmarshal(raw, &cfg)
		return cfg, err
	}, len(tieringConfigPrefix)+1, rq.bucket, len(tieringConfigPrefix), tieringConfigPrefix, tieringConfigPrefix+token)
	if err != nil {
		return err
	}
	out := struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketIntelligentTieringConfigurationsResult"`
		ContinuationToken     string   `xml:",omitempty"`
		NextContinuationToken string   `xml:",omitempty"`
		IsTruncated           bool
		Configurations        []entry `xml:"IntelligentTieringConfiguration"`
	}{ContinuationToken: token, Configurations: configs}
	if len(configs) > 100 {
		out.IsTruncated = true
		out.NextContinuationToken = configs[99].ID
		out.Configurations = configs[:100]
	}
	writeXML(w, 200, out)
	return nil
}
