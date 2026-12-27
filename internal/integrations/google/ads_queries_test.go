package google

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Google refuses a query that filters on another resource's field without selecting it
// (EXPECTED_REFERENCED_FIELD_IN_SELECT_CLAUSE). Until 2026-12-28 twelve queries did, so sitelinks,
// logos, lead pages and audience signals of a campaign were never read. This reads every query
// written in this package; a value put in while it runs shows as "?".
func TestQueriesSelectWhatTheyFilterOn(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	field := regexp.MustCompile(`\b([a-z_]+)\.[a-z_.]+`)
	seen := 0
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		inner := map[ast.Expr]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			e, ok := n.(ast.Expr)
			if !ok || inner[e] {
				return true
			}
			q := literalText(e, inner)
			if !strings.HasPrefix(q, "SELECT ") || !strings.Contains(q, " FROM ") || !strings.Contains(q, " WHERE ") {
				return true
			}
			seen++
			fields, rest, _ := strings.Cut(strings.TrimPrefix(q, "SELECT "), " FROM ")
			from, where, _ := strings.Cut(rest, " WHERE ")
			from = strings.TrimSpace(from)
			// Quoted values can hold dots of their own (a page address).
			where = regexp.MustCompile(`'[^']*'`).ReplaceAllString(where, "''")
			for _, m := range field.FindAllStringSubmatch(where, -1) {
				if m[1] == from || m[1] == "segments" || strings.Contains(" "+strings.ReplaceAll(fields, ",", " ")+" ", " "+m[0]+" ") {
					continue
				}
				t.Errorf("%s: filters on %s without selecting it:\n%s", fset.Position(e.Pos()), m[0], q)
			}
			return true
		})
	}
	if seen < 20 {
		t.Errorf("only %d queries found, so the check no longer reads them", seen)
	}
}

// literalText joins a string expression ("a" + b + "c" is "a?c") and marks its parts as read.
func literalText(e ast.Expr, inner map[ast.Expr]bool) string {
	switch x := e.(type) {
	case *ast.BasicLit:
		if s, err := strconv.Unquote(x.Value); err == nil && x.Kind == token.STRING {
			return s
		}
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			inner[x.X], inner[x.Y] = true, true
			return literalText(x.X, inner) + literalText(x.Y, inner)
		}
	}
	return "?"
}

func adsServer(t *testing.T, h http.HandlerFunc) Ads {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
}

const concurrent = `{"error":{"message":"Request contains an invalid argument.","details":[{"errors":[{"errorCode":{"databaseError":"CONCURRENT_MODIFICATION"}}]}]}}`

func TestWritesThatMeetAreTriedAgain(t *testing.T) {
	old := writeWaitBase
	writeWaitBase = time.Millisecond
	t.Cleanup(func() { writeWaitBase = old })
	calls := 0
	a := adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls < 3 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, concurrent)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1/campaigns/2"}]}`)
	})
	if err := a.RemoveCampaign(context.Background(), "1", "2"); err != nil || calls != 3 {
		t.Fatalf("after %d calls: %v", calls, err)
	}

	// It gives up after maxWriteTries, and any other refusal is never sent again.
	calls = 0
	a = adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, concurrent)
	})
	var refused *AdsError
	if err := a.RemoveCampaign(context.Background(), "1", "2"); !errors.As(err, &refused) || calls != maxWriteTries {
		t.Fatalf("after %d calls: %v", calls, err)
	}
	calls = 0
	a = adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, strings.Replace(concurrent, "CONCURRENT_MODIFICATION", "POLICY_ERROR", 1))
	})
	if err := a.RemoveCampaign(context.Background(), "1", "2"); err == nil || calls != 1 {
		t.Fatalf("another refusal: %d calls, %v", calls, err)
	}
}

func TestCampaignStatus(t *testing.T) {
	body := `{"results":[{"campaign":{"id":"2","status":"PAUSED"}}]}`
	a := adsServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	if st, err := a.CampaignStatus(context.Background(), "1", "2"); err != nil || st != "PAUSED" {
		t.Fatalf("status %q %v", st, err)
	}
	body = `{}`
	if st, err := a.CampaignStatus(context.Background(), "1", "2"); err != nil || st != "REMOVED" {
		t.Fatalf("a campaign Google does not know: %q %v", st, err)
	}
	if _, err := a.CampaignStatus(context.Background(), "1", "2 OR 1=1"); err == nil {
		t.Fatal("only digits may go into the query")
	}
}
