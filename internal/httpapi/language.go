package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

const languageCookie = "lang"

// languages starts with the default. A first visit is always in English; the
// browser's own preference is not used.
var languages = []string{"en", "es"}

// texts holds every sentence of the page in one language.
type texts struct {
	// T is for the template, which fails on a name that does not exist.
	T map[string]any
	// Messages is for the script.
	Messages map[string]string
}

var pageTexts = func() map[string]texts {
	all := make(map[string]texts)
	for _, language := range languages {
		raw, err := web.ReadFile("web/" + language + ".json")
		if err != nil {
			panic(err)
		}
		var t texts
		var messages struct{ Messages map[string]string }
		if err := errors.Join(json.Unmarshal(raw, &t.T), json.Unmarshal(raw, &messages)); err != nil {
			panic(fmt.Sprintf("%s.json: %v", language, err))
		}
		delete(t.T, "messages")
		t.Messages = messages.Messages
		all[language] = t
	}
	return all
}()

func (t texts) say(name string, args ...any) string {
	text, _ := t.T[name].(string)
	if len(args) == 0 {
		return text
	}
	return fmt.Sprintf(text, args...)
}

// chooseLanguage prefers the address over the cookie, so that a shared link shows
// what the sender saw. The second result tells whether the visitor asked for it.
func chooseLanguage(r *http.Request) (string, bool) {
	if asked := r.URL.Query().Get("lang"); slices.Contains(languages, asked) {
		return asked, true
	}
	if c, err := r.Cookie(languageCookie); err == nil && slices.Contains(languages, c.Value) {
		return c.Value, false
	}
	return languages[0], false
}

func (s *Server) rememberLanguage(w http.ResponseWriter, language string) {
	http.SetCookie(w, &http.Cookie{
		Name:     languageCookie,
		Value:    language,
		Path:     "/",
		MaxAge:   365 * 24 * 3600,
		HttpOnly: true,
		Secure:   strings.HasPrefix(s.opts.PublicURL, "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

func pageAddress(publicURL, language string) string {
	if language == languages[0] {
		return publicURL + "/"
	}
	return publicURL + "/?lang=" + language
}
