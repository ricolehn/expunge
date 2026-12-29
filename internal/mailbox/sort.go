package mailbox

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap"

	"github.com/ricolehn/expunge/internal/store"
)

// Positions remembers how far each folder has been sorted.
type Positions interface {
	Folder(ctx context.Context, name string) (store.Folder, error)
	SetFolder(ctx context.Context, name string, f store.Folder) error
}

// Sort files the new mail in the inbox and the spam folder. filed is called
// for every run that gets mail, before it is moved. Mail that has nothing to
// do with a request stays where it is.
func (a *Account) Sort(ctx context.Context, pos Positions, d *store.Directory, filed func(run string) error) error {
	folders := map[string]string{} // run to tag
	for tag, run := range d.Tags {
		if run != "" {
			folders[run] = tag
		}
	}
	return a.with(ctx, func(b *box) error {
		late := newPerson(store.Purge{}, nil) // answers about people who are deleted
		for _, from := range []string{"INBOX", b.use[imap.JunkAttr]} {
			if from == "" {
				continue
			}
			st, err := b.c.Select(from, false)
			if err != nil {
				return err
			}
			p, err := pos.Folder(ctx, from)
			if err != nil {
				return err
			}
			if p.Validity != st.UidValidity { // first time, or the server numbered everything anew
				p = store.Folder{Validity: st.UidValidity}
			}
			since := new(imap.SeqSet)
			since.AddRange(p.LastUID+1, 0)
			ids, err := b.uids(&imap.SearchCriteria{Uid: since})
			if err != nil {
				return err
			}
			// "5:*" also returns the last message if its number is below 5
			ids = slices.DeleteFunc(ids, func(id uint32) bool { return id <= p.LastUID })
			for part := range slices.Chunk(ids, chunk) {
				to := map[string][]uint32{}
				var bin []uint32
				err := b.each(part, whole, func(uid uint32, raw []byte) {
					switch k, run := owner(read(raw), d); k {
					case mine:
						to[run] = append(to[run], uid)
					case unclear:
						to[""] = append(to[""], uid)
					case gone:
						bin = append(bin, uid)
						head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
						late.remember(head)
					}
				})
				if err != nil {
					return err
				}
				for run, uids := range to {
					folder := b.folder(unassigned)
					if run != "" {
						folder = b.folder(folders[run])
						if err := filed(run); err != nil {
							return err
						}
					}
					if err := b.move(uids, folder); err != nil {
						return err
					}
				}
				if err := b.discard(from, bin); err != nil {
					return err
				}
				p.LastUID = part[len(part)-1]
				if err := pos.SetFolder(ctx, from, p); err != nil {
					return err
				}
			}
		}
		if len(late.ids) > 0 {
			return b.emptyTrash(func(header string) bool { return late.marked(header) })
		}
		return nil
	})
}

// discard moves messages of the open folder to the trash, or deletes them if
// there is none.
func (b *box) discard(from string, ids []uint32) error {
	trash := b.use[imap.TrashAttr]
	if trash == "" || trash == from {
		return b.erase(ids)
	}
	return b.move(ids, trash)
}

// emptyTrash deletes the matching messages in the trash for good.
func (b *box) emptyTrash(match func(header string) bool) error {
	trash := b.use[imap.TrashAttr]
	if trash == "" {
		return nil
	}
	ids, err := b.find(trash, nil, headers, match)
	if err != nil {
		return err
	}
	return b.erase(ids)
}

// find opens a folder and returns its matching messages.
func (b *box) find(folder string, since *time.Time, what *imap.BodySectionName, match func(content string) bool) ([]uint32, error) {
	st, err := b.c.Select(folder, false)
	if err != nil || st.Messages == 0 {
		return nil, err
	}
	c := &imap.SearchCriteria{}
	if since != nil {
		c.Since = *since
	}
	ids, err := b.uids(c)
	if err != nil {
		return nil, err
	}
	var found []uint32
	err = b.each(ids, what, func(uid uint32, content []byte) {
		if match(string(content)) {
			found = append(found, uid)
		}
	})
	return found, err
}

// Purge deletes everything that belongs to one person for good: the letters,
// the answers, Expunge's emails to them and mail that only mentions them. ids
// are the Message-IDs of the letters.
func (a *Account) Purge(ctx context.Context, p store.Purge, ids []string) error {
	who := newPerson(p, ids)
	since := p.Since.Add(-48 * time.Hour) // the server's clock and time zone may differ
	return a.with(ctx, func(b *box) error {
		trash := b.use[imap.TrashAttr]
		own := b.folder(p.Tag)
		remove := func(folder string, since *time.Time, what *imap.BodySectionName, match func(string) bool) error {
			found, err := b.find(folder, since, what, func(content string) bool {
				if !match(content) {
					return false
				}
				who.remember(content)
				return true
			})
			if err != nil {
				return err
			}
			return b.discard(folder, found)
		}

		if slices.Contains(b.names, own) {
			if err := remove(own, nil, headers, func(string) bool { return true }); err != nil {
				return err
			}
		}
		// Mail that Expunge didn't file may only mention the person in its text.
		for _, folder := range []string{"INBOX", b.folder(unassigned)} {
			if folder != "INBOX" && !slices.Contains(b.names, folder) {
				continue
			}
			err := remove(folder, &since, whole, func(raw string) bool { return who.mentioned(read([]byte(raw)).all) })
			if err != nil {
				return err
			}
		}
		// Gmail has everything but spam and trash in one folder.
		rest := []string{b.use[imap.AllAttr], b.use[imap.JunkAttr]}
		if rest[0] == "" {
			rest = b.names
		}
		for _, folder := range rest {
			if folder == "" || folder == trash {
				continue
			}
			if err := remove(folder, &since, headers, func(h string) bool { return who.marked(read([]byte(h)).all) }); err != nil {
				return err
			}
		}
		if err := b.emptyTrash(func(h string) bool { return who.marked(read([]byte(h)).all) }); err != nil {
			return err
		}
		if slices.Contains(b.names, own) {
			if _, err := b.c.Select("INBOX", true); err != nil { // leave the folder before deleting it
				return err
			}
			return b.c.Delete(own)
		}
		return nil
	})
}

// Clean deletes unassigned mail that came before a day.
func (a *Account) Clean(ctx context.Context, before time.Time) error {
	return a.with(ctx, func(b *box) error {
		folder := b.folder(unassigned)
		if !slices.Contains(b.names, folder) {
			return nil
		}
		if _, err := b.c.Select(folder, false); err != nil {
			return err
		}
		ids, err := b.uids(&imap.SearchCriteria{Before: before})
		if err != nil || len(ids) == 0 {
			return err
		}
		old := newPerson(store.Purge{}, nil)
		if err := b.each(ids, headers, func(_ uint32, h []byte) { old.remember(string(h)) }); err != nil {
			return err
		}
		if err := b.discard(folder, ids); err != nil {
			return err
		}
		return b.emptyTrash(old.marked)
	})
}
