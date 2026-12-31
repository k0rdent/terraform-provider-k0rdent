package provider

// createRefusal is what the user reads about a create that can't work.
type createRefusal struct {
	Summary string `json:"summary,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func (r createRefusal) none() bool { return r.Summary == "" }
