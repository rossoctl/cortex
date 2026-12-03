package pipeline

// SubjectIdentity returns an Identity that carries only a subject: no
// client ID and no scopes. Listeners use it when a trusted header, not a
// validated token, names the requester.
func SubjectIdentity(subject string) Identity { return subjectIdentity(subject) }

type subjectIdentity string

func (s subjectIdentity) Subject() string  { return string(s) }
func (s subjectIdentity) ClientID() string { return "" }
func (s subjectIdentity) Scopes() []string { return nil }
