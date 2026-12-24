package integration

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/webdav"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func mountLocalWebDAV(t *testing.T) (string, func(), func(string, string, string, map[string]string, int) *httptest.ResponseRecorder) {
	t.Helper()
	configDir := t.TempDir()
	prevConfig := conf.Conf
	conf.Conf = conf.DefaultConfig(configDir)
	t.Cleanup(func() { conf.Conf = prevConfig })
	if err := os.MkdirAll(conf.Conf.TempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dsn := filepath.Join(configDir, "dav.db") + "?_txlock=immediate"
	openDB := func() {
		database, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		db.Init(database)
	}
	openDB()
	t.Cleanup(db.Close)

	root, mount := t.TempDir(), "/"+t.Name()
	ctx := context.WithValue(context.Background(), conf.UserKey, &model.User{BasePath: mount, Role: model.ADMIN, Permission: 0x71FF})
	addition, err := json.Marshal(map[string]any{"root_folder_path": root, "show_hidden": true})
	if err != nil {
		t.Fatal(err)
	}
	id, err := op.CreateStorage(ctx, model.Storage{MountPath: mount, Driver: "Local", Addition: string(addition)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(ctx, id); err != nil {
			t.Error(err)
		}
	})
	h := &webdav.Handler{
		Prefix: "/dav", LockSystem: webdav.NewMemLS(),
		Logger: func(_ *http.Request, err error) { t.Log(err) },
	}
	return root, func() {
			db.Close()
			openDB()
		}, func(method, name, body string, headers map[string]string, status int) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(method, "/dav"+name, strings.NewReader(body)).WithContext(ctx)
			for name, value := range headers {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != status {
				t.Fatalf("%s %s: got %d, want %d; %s", method, name, w.Code, status, w.Body.String())
			}
			return w
		}
}

func writeLocal(t *testing.T, root, name, contents string) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWebDAVLockLifecycle(t *testing.T) {
	root, _, call := mountLocalWebDAV(t)
	writeLocal(t, root, "my notes.txt", "note")
	name := "/my%20notes.txt"
	lockBody := `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	grant := call("LOCK", name, lockBody, map[string]string{"Depth": "0", "Timeout": "Second-20"}, http.StatusOK)
	token := grant.Header().Get("Lock-Token")
	if len(token) < 3 || !strings.HasPrefix(token, "<") || !strings.HasSuffix(token, ">") {
		t.Fatalf("malformed Lock-Token: %q", token)
	}
	checkResponse := func(w *httptest.ResponseRecorder, timeout string) {
		t.Helper()
		var lock struct {
			Root    string `xml:"lockdiscovery>activelock>lockroot>href"`
			Token   string `xml:"lockdiscovery>activelock>locktoken>href"`
			Timeout string `xml:"lockdiscovery>activelock>timeout"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &lock); err != nil {
			t.Fatal(err)
		}
		if lock.Root != "/dav"+name || "<"+lock.Token+">" != token || lock.Timeout != timeout {
			t.Fatalf("lock response = %+v; expected %s, %s, %s", lock, "/dav"+name, token, timeout)
		}
	}
	checkResponse(grant, "Second-20")
	refresh := call("LOCK", name, "", map[string]string{"If": "(" + token + ")", "Timeout": "Second-60"}, http.StatusOK)
	checkResponse(refresh, "Second-60")
	patchBody := `<D:propertyupdate xmlns:D="DAV:" xmlns:N="urn:notes"><D:set><D:prop><N:note>locked edit</N:note></D:prop></D:set></D:propertyupdate>`
	call("PROPPATCH", name, patchBody, map[string]string{"If": "(" + token + ")"}, http.StatusMultiStatus)
	call("UNLOCK", name, "", map[string]string{"Lock-Token": token}, http.StatusNoContent)
	call("LOCK", name, lockBody, map[string]string{"Depth": "0"}, http.StatusOK)
}

func TestWebDAVCopyMovePropertyLifecycle(t *testing.T) {
	root, reopenDB, call := mountLocalWebDAV(t)
	writeLocal(t, root, "source_50%/notes.txt", "source contents")
	writeLocal(t, root, "target/notes.txt", "unrelated sibling")
	writeLocal(t, root, "target/final.txt", "old destination")
	const namespace = "urn:openlist:notes"
	patch := func(name, label string) {
		t.Helper()
		body := `<D:propertyupdate xmlns:D="DAV:" xmlns:N="` + namespace + `" xmlns:T="urn:label"><D:set><D:prop xml:lang="en"><N:note><T:label>` + label + `</T:label></N:note></D:prop></D:set></D:propertyupdate>`
		w := call("PROPPATCH", name, body, nil, http.StatusMultiStatus)
		if !strings.Contains(w.Body.String(), "200 OK") {
			t.Fatalf("PROPPATCH %s: %s", name, w.Body.String())
		}
	}
	property := func(name, label string) {
		t.Helper()
		body := `<D:propfind xmlns:D="DAV:" xmlns:N="` + namespace + `"><D:prop><N:note/></D:prop></D:propfind>`
		w := call("PROPFIND", name, body, map[string]string{"Depth": "0"}, http.StatusMultiStatus)
		var result struct {
			Status string `xml:"response>propstat>status"`
			Prop   struct {
				Note struct {
					Lang  string `xml:"http://www.w3.org/XML/1998/namespace lang,attr"`
					Label string `xml:"urn:label label"`
				} `xml:"urn:openlist:notes note"`
			} `xml:"response>propstat>prop"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if label == "" {
			if !strings.Contains(result.Status, "404 Not Found") {
				t.Fatalf("PROPFIND %s: expected missing property: %s", name, w.Body.String())
			}
		} else if !strings.Contains(result.Status, "200 OK") || result.Prop.Note.Lang != "en" || result.Prop.Note.Label != label {
			t.Fatalf("PROPFIND %s: expected localized note %q: %s", name, label, w.Body.String())
		}
	}
	contents := func(name, value string) {
		t.Helper()
		filename := filepath.Join(root, filepath.FromSlash(name))
		got, err := os.ReadFile(filename)
		if err != nil || string(got) != value {
			t.Fatalf("%s: read %q, %v; want %q", name, got, err, value)
		}
	}
	const source = "/source_50%25"
	patch(source, "collection")
	patch(source+"/notes.txt", "original")
	patch("/target/final.txt", "old")
	reopenDB()
	property(source+"/notes.txt", "original")

	call("COPY", source, "", map[string]string{"Destination": "/dav/shallow", "Depth": "0"}, http.StatusCreated)
	property("/shallow", "collection")
	writeLocal(t, root, "shallow/notes.txt", "new child")
	property("/shallow/notes.txt", "")
	call("COPY", source, "", map[string]string{"Destination": "/dav/full", "Depth": "infinity"}, http.StatusCreated)
	contents("full/notes.txt", "source contents")
	property("/full/notes.txt", "original")

	call("MOVE", "/full/notes.txt", "", map[string]string{"Destination": "/dav/target/final.txt", "Overwrite": "F"}, http.StatusPreconditionFailed)
	contents("full/notes.txt", "source contents")
	contents("target/final.txt", "old destination")
	call("MOVE", "/full/notes.txt", "", map[string]string{"Destination": "/dav/target/final.txt", "Overwrite": "T"}, http.StatusNoContent)
	contents("target/final.txt", "source contents")
	contents("target/notes.txt", "unrelated sibling")
	property("/target/final.txt", "original")
	if _, err := os.Stat(filepath.Join(root, "full", "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("source should no longer exist after MOVE, got %v", err)
	}
	writeLocal(t, root, "full/notes.txt", "replacement")
	property("/full/notes.txt", "")

	call("COPY", source+"/notes.txt", "", map[string]string{"Destination": "/dav/target/final.txt", "Overwrite": "F"}, http.StatusPreconditionFailed)
	call("COPY", source+"/notes.txt", "", map[string]string{"Destination": "/dav/target/final.txt", "Overwrite": "T"}, http.StatusNoContent)
	call("DELETE", "/target/final.txt", "", nil, http.StatusNoContent)
	writeLocal(t, root, "target/final.txt", "replacement")
	property("/target/final.txt", "")
}
