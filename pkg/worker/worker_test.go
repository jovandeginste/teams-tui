package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/jovandeginste/teams-tui/pkg/archive"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	testFlushType   = "flush"
	testReceivedDir = "received"
	testProfileKU   = "jo.vandeginste@kuleuven.be"
	testProfileHoc  = "jo@hockeyrotselaar.be"
)

func TestWorkerRunAndFlush(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "teams.db")

	rawFlush, err := json.Marshal(sampleFlushPayload())
	require.NoError(t, err)

	var out bytes.Buffer

	require.NoError(t, Run(context.Background(), dbPath, bytes.NewBuffer(append(rawFlush, '\n')), &out))

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], `"type":"init"`)
	require.Contains(t, lines[1], `"type":"group-names"`)
	require.Contains(t, lines[1], `"name":"Alice Smith"`)

	store, err := archive.Open(dbPath)
	require.NoError(t, err)

	msgs, err := store.Messages(context.Background(), archive.Filter{Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, "Alice Smith", msgs[0].ChannelName)
	require.Len(t, msgs[0].Attachments, 1)
	require.Equal(t, "notes.txt", msgs[0].Attachments[0].Filename)
	require.Equal(t, "txt", msgs[0].Attachments[0].Extension)
	require.Equal(t, int64(len("hello attachment content")), msgs[0].Attachments[0].Size)

	attPath := store.AttachmentPath(msgs[0].Attachments[0])
	info, err := os.Stat(attPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o400), info.Mode().Perm())

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)

	_, _, err = w.SaveAttachment(make([]byte, DefaultMaxAttachmentSize), "bin")
	require.Error(t, err)

	w.SetMaxAttachmentSize(8)

	_, _, err = w.SaveAttachment(make([]byte, 8), "bin")
	require.Error(t, err)
}

func TestWorkerCachedAttachmentFlushDoesNotDeadlock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "teams.db")

	pngData := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x01})
	chanID := "19:group1@thread.v2"
	rec := RecordPayload{ //nolint:exhaustruct_v5
		ID:        1700000001000,
		ChannelID: &chanID,
		Direction: testReceivedDir,
		Content:   "first with inline image",
		AttachmentTasks: []AttachmentDescriptor{{ //nolint:exhaustruct_v5
			Key:        "ams:shared-obj",
			Filename:   "shared.png",
			Extension:  "png",
			DataBase64: pngData,
		}},
	}
	msg1 := RequestMessage{Type: testFlushType, Records: []RecordPayload{rec}} //nolint:exhaustruct_v5
	rec.ID = 1700000002000
	msg2 := RequestMessage{Type: msg1.Type, Records: []RecordPayload{rec}} //nolint:exhaustruct_v5

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)
	require.NoError(t, w.HandleFlush(context.Background(), msg1))
	w.waitForAttachmentJobs()
	require.NoError(t, w.HandleFlush(context.Background(), msg2))
	w.waitForAttachmentJobs()

	store, err := archive.Open(dbPath)
	require.NoError(t, err)

	msgs, err := store.Messages(context.Background(), archive.Filter{Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[0].Attachments, 1)
	require.Len(t, msgs[1].Attachments, 1)
}

func TestWorkerFormatAndAttachmentExtraction(t *testing.T) {
	html := `<p>Hello <span itemtype="http://schema.skype.com/Mention">Alice</span></p>` +
		`<pre class="language-go">fmt.Println(&quot;hi&quot;)</pre>` +
		`<img itemtype="http://schema.skype.com/AMSImage" id="0-weu-d1-abc123" src="https://eu-api.asm.skype.com/v1/objects/0-weu-d1-abc123/views/imgo" alt="image">`

	text := HTMLToText(html)
	require.Contains(t, text, "Hello Alice")
	require.Contains(t, text, "```go\nfmt.Println(\"hi\")\n```")
	require.NotContains(t, text, "0-weu-d1-abc123")

	filesJSON := `[{"fileName":"report.pdf","fileType":"pdf","objectUrl":"https://tenant.sharepoint.com/sites/Team/Shared%20Documents/report.pdf"}]`
	atts := ExtractChatSvcAttachments(html, filesJSON)
	require.Len(t, atts, 2)
	require.Equal(t, "report.pdf", atts[0].Filename)
	require.Equal(t, "pdf", atts[0].Extension)
	require.Equal(t, "ams:0-weu-d1-abc123", atts[1].Key)
	require.True(t, atts[1].IsInlineImage)

	require.Equal(t, "png", DetectBufferExtension([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}))
	require.Equal(t, "pdf", DetectBufferExtension([]byte("%PDF-1.7")))
}

func sampleFlushPayload() RequestMessage {
	chanID := "19:group1@thread.v2"
	chanType := "group chat"
	author1 := "8:orgid:00000000-0000-0000-0000-000000000001"
	author1Name := "Alice Smith"
	author2 := "8:orgid:00000000-0000-0000-0000-000000000002"
	author2Name := "Bob Jones"

	return RequestMessage{ //nolint:exhaustruct_v5
		Type: testFlushType,
		Authors: []AuthorPayload{
			{ID: author1, Name: &author1Name},
			{ID: author2, Name: &author2Name},
		},
		Records: []RecordPayload{{ //nolint:exhaustruct_v5
			ID:          1700000000000,
			ChannelID:   &chanID,
			ChannelType: &chanType,
			Direction:   testReceivedDir,
			AuthorID:    &author1,
			AuthorName:  &author1Name,
			Content:     "Hi @Bob Jones",
			Mentions:    []MentionPayload{{ID: author2, Name: &author2Name}},
			Attachments: []AttachmentPayload{{ //nolint:exhaustruct_v5
				MessageID:  1700000000000,
				Filename:   "notes.txt",
				Extension:  "txt",
				DataBase64: base64.StdEncoding.EncodeToString([]byte("hello attachment content")),
			}},
		}},
		LastSyncs: []LastSyncPayload{{ChannelID: chanID, SyncTS: 1700000005000}},
		GroupNameRequests: []GroupNameRequest{{
			ChannelID: chanID,
			Me:        &UserInfo{ID: author2, Name: author2Name},
		}},
	}
}

func TestUpsertAuthorDecodesHTMLEntities(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "teams.db")

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)

	name := "Nick &apos;s Heeren &amp; co"

	require.NoError(t, upsertAuthor(w.db, "8:orgid:nick", &name))

	var got string

	require.NoError(t, w.db.Raw("SELECT name FROM authors WHERE id = ?", "8:orgid:nick").Scan(&got).Error)
	require.Equal(t, "Nick 's Heeren & co", got)
}

//nolint:funlen
func TestWorkerProfilesAreSeparated(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "teams.db")

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)

	profileA := testProfileKU
	profileB := testProfileHoc

	chanA, chanB := "19:chan-a@thread.tacv2", "19:chan-b@thread.tacv2"
	chanNameA, chanNameB := "KU Leuven", "Hockey"
	chanType := "channel"
	authorA, authorB := "8:orgid:11111111-1111-1111-1111-111111111111", "8:orgid:22222222-2222-2222-2222-222222222222"
	authorName := "Jo"

	require.NoError(t, w.HandleFlush(context.Background(), RequestMessage{ //nolint:exhaustruct_v5
		Type:    testFlushType,
		Profile: profileA,
		Channels: []ChannelPayload{
			{ID: chanA, Name: &chanNameA, Type: &chanType, TeamName: nil},
		},
		Records: []RecordPayload{{ //nolint:exhaustruct_v5
			ID:          1700000000000,
			ChannelID:   &chanA,
			ChannelType: &chanType,
			Direction:   testReceivedDir,
			AuthorID:    &authorA,
			AuthorName:  &authorName,
			Content:     "ku leuven message",
		}},
	}))

	require.NoError(t, w.HandleFlush(context.Background(), RequestMessage{ //nolint:exhaustruct_v5
		Type:    testFlushType,
		Profile: profileB,
		Channels: []ChannelPayload{
			{ID: chanB, Name: &chanNameB, Type: &chanType, TeamName: nil},
		},
		Records: []RecordPayload{{ //nolint:exhaustruct_v5
			ID:          1700000060000,
			ChannelID:   &chanB,
			ChannelType: &chanType,
			Direction:   testReceivedDir,
			AuthorID:    &authorB,
			AuthorName:  &authorName,
			Content:     "hockey message",
		}},
	}))

	store, err := archive.Open(dbPath)
	require.NoError(t, err)

	ctx := context.Background()

	profiles, err := store.Profiles(ctx)
	require.NoError(t, err)
	require.Len(t, profiles, 2)

	msgsA, err := store.Messages(ctx, archive.Filter{Profile: profileA, Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgsA, 1)
	require.Equal(t, "ku leuven message", msgsA[0].Content)

	msgsB, err := store.Messages(ctx, archive.Filter{Profile: profileB, Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgsB, 1)
	require.Equal(t, "hockey message", msgsB[0].Content)

	channelsA, err := store.ChannelsFiltered(ctx, profileA, "", "")
	require.NoError(t, err)
	require.Len(t, channelsA, 1)
	require.Equal(t, "KU Leuven", channelsA[0].Name)
	require.Equal(t, int64(1), channelsA[0].Messages)

	channelsB, err := store.ChannelsFiltered(ctx, profileB, "", "")
	require.NoError(t, err)
	require.Len(t, channelsB, 1)
	require.Equal(t, "Hockey", channelsB[0].Name)
}

func TestWorkerClaimsLegacyRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "teams.db")

	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.NoError(t, db.Exec(`
		CREATE TABLE authors (id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE channels (id TEXT PRIMARY KEY, name TEXT, team_name TEXT, type TEXT, last_sync TIMESTAMP);
		CREATE TABLE messages (id INTEGER PRIMARY KEY, thread_id INTEGER, channel_id TEXT, direction TEXT, author_id TEXT, content TEXT, reactions TEXT, timestamp TIMESTAMP, recorded_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);
		INSERT INTO channels (id, name, type) VALUES ('19:legacy@thread.tacv2', 'Legacy', 'channel');
		INSERT INTO messages (id, channel_id, direction, content) VALUES (1700000000000, '19:legacy@thread.tacv2', 'received', 'old message');
	`).Error)

	rawDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)

	profile := testProfileKU
	require.NoError(t, w.HandleFlush(context.Background(), RequestMessage{ //nolint:exhaustruct_v5
		Type: testFlushType, Profile: profile,
	}))

	store, err := archive.Open(dbPath)
	require.NoError(t, err)

	msgs, err := store.Messages(context.Background(), archive.Filter{Profile: profile, Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, "old message", msgs[0].Content)
}

//nolint:funlen
func TestWorkerSameChannelAcrossProfiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "teams.db")

	w, err := New(context.Background(), dbPath, nil)
	require.NoError(t, err)

	profileA := testProfileKU
	profileB := testProfileHoc
	notesID := "48:notes"
	notesName := "Jo Vandeginste"
	chatType := "direct chat"
	authorA := "8:orgid:09fc2ad1-8b48-4f1a-8d4f-d824bbac85cc"
	authorB := "8:orgid:8992a36c-472a-4ff6-a5a4-8f97504a38c4"

	for _, item := range []struct {
		profile string
		id      int64
		author  string
		content string
	}{
		{profileA, 1700000000000, authorA, "ku leuven note"},
		{profileB, 1700000060000, authorB, "hockey note"},
	} {
		channelID, name, ctype := notesID, notesName, chatType
		authorID, authorName, content := item.author, "Jo Vandeginste", item.content
		profile := item.profile

		require.NoError(t, w.HandleFlush(context.Background(), RequestMessage{ //nolint:exhaustruct_v5
			Type:    "flush",
			Profile: profile,
			Channels: []ChannelPayload{
				{ID: channelID, Name: &name, Type: &ctype, TeamName: nil},
			},
			Records: []RecordPayload{{ //nolint:exhaustruct_v5
				ID:          item.id,
				ChannelID:   &channelID,
				ChannelType: &ctype,
				Direction:   "sent",
				AuthorID:    &authorID,
				AuthorName:  &authorName,
				Content:     content,
			}},
		}))
	}

	store, err := archive.Open(dbPath)
	require.NoError(t, err)

	ctx := context.Background()

	channelsA, err := store.ChannelsFiltered(ctx, profileA, "", "")
	require.NoError(t, err)
	require.Len(t, channelsA, 1)
	require.Equal(t, int64(1), channelsA[0].Messages)

	channelsB, err := store.ChannelsFiltered(ctx, profileB, "", "")
	require.NoError(t, err)
	require.Len(t, channelsB, 1)
	require.Equal(t, int64(1), channelsB[0].Messages)

	msgsA, err := store.Messages(ctx, archive.Filter{Profile: profileA, Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgsA, 1)
	require.Equal(t, "ku leuven note", msgsA[0].Content)

	msgsB, err := store.Messages(ctx, archive.Filter{Profile: profileB, Limit: 10}) //nolint:exhaustruct_v5
	require.NoError(t, err)
	require.Len(t, msgsB, 1)
	require.Equal(t, "hockey note", msgsB[0].Content)
}
