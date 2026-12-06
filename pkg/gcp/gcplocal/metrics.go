package gcplocal

import "net/http"

// ServiceMetric is a sample from a local Google Cloud service. The Monitoring
// recorder owns descriptors, intervals and storage.
type ServiceMetric struct {
	Project, Type, ResourceType string
	ResourceLabels, Labels      map[string]string
	Value                       float64
}

type MetricRecorder func(...ServiceMetric)

// StatusWriter observes the status without buffering the response.
type StatusWriter struct {
	http.ResponseWriter
	Code int
}

func (w *StatusWriter) WriteHeader(code int) {
	if w.Code == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.Code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *StatusWriter) Write(b []byte) (int, error) {
	if w.Code == 0 {
		w.Code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *StatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *StatusWriter) Flush() {
	if w.Code == 0 {
		w.Code = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
