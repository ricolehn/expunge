# Expunge

Expunge is a website you host yourself. It asks data brokers to delete a person's data. Data brokers are companies that collect personal data and sell it.

It is made for you and a few people you invite, in the EU/EEA and the UK. It is free and built on [Delistd](https://github.com/drumandbytes/delistd), which does the emailing and reads the answers.

What happens:

1. You give someone an access token.
2. They log in, enter their details, confirm their email address and sign an authorization.
3. Expunge emails about 215 to 260 European and worldwide brokers from one shared Gmail account. If you offer it, people can add about 550 US brokers.
4. It reads the answers and opens confirmation links by itself. Whatever needs a person (a web form, an ID, a phone call) is skipped and counted.
5. 45 days after the last request, the person gets a summary by email. 30 days later, their data is deleted.

**Nothing is sent at first.** Dry run is on by default: you can click through everything, but no email leaves the server.

## What you need

- A server with Docker, best in the EU and with an encrypted disk
- A domain name and a reverse proxy that handles HTTPS, such as Caddy
- A Gmail account that is used only for Expunge

## Set it up

### 1. Get the image

Publish a release on GitHub. This builds the image and puts it at `ghcr.io/ricolehn/expunge`:

| GitHub release | Example | Image tags |
|---|---|---|
| Normal release | `v1.3.4` | `latest`, `v1.3.4` |
| Pre-release | `v1.4.0-beta2` | `beta`, `v1.4.0-beta2` |

The image is public, because this repository is. It contains only the program, no settings and no data. If the server can't download it, the package may still be private: set it to public on GitHub, or log in on the server with `docker login ghcr.io`.

You can also build it yourself from a copy of this repository, without a release:

```
docker build -t ghcr.io/ricolehn/expunge:latest .
```

### 2. Prepare Gmail

1. Create a Gmail account only for Expunge. Expunge sorts and deletes emails in it, so don't use your own.
2. Turn on 2-Step Verification.
3. Create an [app password](https://myaccount.google.com/apppasswords). Expunge uses this instead of the account's password.

Don't add more accounts to get around Gmail's limits. Google forbids it.

### 3. Fill in the settings

Put `compose.yaml` and `.env.example` in a folder on the server. Then:

```
cp .env.example .env
chmod 600 .env
```

`.env` explains every setting. For a start, fill in these:

| Setting | What to enter |
|---|---|
| `EXPUNGE_BASE_URL` | The address of the site, such as `https://expunge.example.com` |
| `EXPUNGE_SECRET` | The output of `openssl rand -hex 32` |
| `EXPUNGE_OPERATOR_NAME` | Your name. Users see it in the privacy notice and in the authorization |
| `EXPUNGE_ADMIN_EMAIL` | Your own address. Expunge writes to you if something is wrong |
| `EXPUNGE_GMAIL_ADDRESS` | The shared Gmail address |
| `EXPUNGE_GMAIL_APP_PASSWORD` | The app password |

`.env` holds the passwords. Never commit it.

### 4. Check and start it

```
docker compose run --rm expunge check
docker compose up -d
```

`check` tests the settings, Delistd and the login to Gmail, and says what is wrong. It sends nothing.

After a change in `.env`, run both commands again.

### 5. Add HTTPS

Expunge listens on `127.0.0.1:8080` only. With Caddy, this is the whole configuration:

```
expunge.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

Another proxy has to pass on the `Host` and `X-Forwarded-For` headers. Expunge needs them to limit failed logins and to refuse forms sent from other websites.

## Try it without sending anything

Leave `EXPUNGE_DRY_RUN=true` and make a token for yourself:

```
docker compose exec expunge expunge token create --label "Me, dry run"
```

Log in with it and go through all the steps. The website shows the emails instead of sending them, and at the end it lists every broker it would have contacted.

To try it on your own computer without a domain, set `EXPUNGE_BASE_URL=http://localhost:8080`. The Gmail app password isn't needed for a dry run.

## First real run

1. Set `EXPUNGE_DRY_RUN=false`, then check and start it again as above.
2. Make a new token. A token works for one run, so the one from the dry run is used up.
3. Start with yourself, then one relative, then others.

**Start slowly.** Gmail may block a new account that suddenly sends hundreds of similar emails. Raise the total step by step:

| Week | `EXPUNGE_DAILY_TOTAL` | |
|---|---|---|
| 1 | 50 | One person at a time: also set `EXPUNGE_MAX_ACTIVE_USERS=1`. Sending takes about 5 days |
| 2 | 100 | Two people again |
| 3 | 200 | |
| 4 and later | 400 | Now you can also set `EXPUNGE_OFFER_US_BROKERS=true` |

This is a careful guess, not a rule from Google. If Gmail refuses emails, Expunge stops for 24 hours, writes to you and then goes on. That email goes through the same account, so it may reach you late. `expunge status` shows a pause right away.

## Commands

Put `docker compose exec expunge` in front of each one:

| Command | What it does |
|---|---|
| `expunge token create --label "Alice"` | Makes a token and shows it once. It expires after 14 days if nobody uses it |
| `expunge token list` | Lists the tokens, without the secret part |
| `expunge token revoke <token id>` | Makes a token stop working. A run that has started goes on |
| `expunge token replace <token id>` | New token for the same person and run, if the old one is lost or leaked |
| `expunge status` | Shows the runs, the queue, the limits and whether sending is paused |
| `expunge resume` | Ends a pause early, once you have fixed the cause |
| `expunge check` | Tests the settings, Delistd and the mail account |
| `expunge run export <run id>` | Prints everything stored about a person |
| `expunge run cancel <run id>` | Stops a run |
| `expunge run delete <run id>` | Stops a run and deletes everything about the person |

Send tokens over a private channel: whoever has a token can log in as that person. A token is not a Gmail password. Never give that one to anyone.

Two people are sent for at the same time, and everyone else waits in line. A place is free as soon as all of a person's requests are out, so nobody has to wait for the 45 days of somebody else.

## Protect people's data

You are responsible for other people's personal data here.

- Use an encrypted disk. Delistd stores the details in plain text, and `.env` holds the passwords.
- You can read all answers in the Gmail account. The privacy notice on the website says so.
- 30 days after the summary, Expunge deletes the details, the results and the emails in Gmail. What stays has no names in it, and the privacy notice lists it. Everyone can delete their data earlier under "My data".
- If somebody asks what is stored about them, use `expunge run export` and look in Gmail under the label it names.

GDPR has an exception for purely private use. If you invite colleagues, it may no longer apply. Check this first:

- Everyone needs a privacy notice and a signed authorization. The website has both. Read them and make sure they fit your case.
- The server should be in the EU.
- A personal Gmail account probably has no data processing agreement. A paid Google Workspace account or a European mail provider may be the safer choice. The last lines of `.env.example` are for other providers, but nobody has tried one yet.

This is not legal advice.

### Backups

Make them while Expunge is stopped, and encrypt them:

```
export GPG_TTY=$(tty)
docker compose stop
docker compose cp expunge:/data - | gpg --symmetric --output expunge-backup.tar.gpg
docker compose start
```

Keep only the last few. An old backup still has the data of people who have deleted theirs.

Also keep a copy of `.env` in a safe place, such as a password manager. Without its `EXPUNGE_SECRET`, all tokens stop working.

**A backup doesn't know what happened after it was made.** Without care, brokers would get emails twice, and deleted people would be back. To restore one on a new server:

1. Copy `compose.yaml` and `.env` there, and set `EXPUNGE_DRY_RUN=true`. No real run goes on while this is set.
2. Put the data back:

   ```
   docker compose create
   gpg --decrypt expunge-backup.tar.gpg | docker compose cp --archive - expunge:/
   docker compose start
   ```

3. Look at `expunge status`. Cancel each run that is `queued` or `sending`: more emails may have gone out after the backup. Delete everyone who has deleted their data since then.
4. Set `EXPUNGE_DRY_RUN=false` and run `docker compose up -d`. Runs that are `waiting` go on.

## Update

```
docker compose pull
docker compose up -d
```

You can do this at any time. Expunge finishes the email it is working on and goes on after the restart. No broker is contacted twice.

## Known limits

- About a third of the 1,642 brokers in Delistd's list have no email address and are never contacted.
- Brokers can ignore a request, or list someone again later. "Deleted" is what the broker says. Expunge can't check it.
- Some brokers may distrust one address that writes for several people, and ask for proof.
- There is one Gmail account. If Google blocks it, everything stops.
- All letters are in English. Switzerland isn't supported yet, because it needs a letter of its own.
- If the server crashes in the middle of an email, Expunge can't know whether it arrived. It doesn't try again, and counts that broker as "Still open or unclear" unless it answers.

## For developers

The program is written in Go. It keeps its data in SQLite and calls Delistd only through its command line.

| Folder | What is in it |
|---|---|
| `cmd/expunge` | The program and its commands |
| `internal/web` | The pages |
| `internal/worker` | Queue, limits, sending, reading answers, deleting |
| `internal/store` | The database. It also enforces the most important rules, such as "no email without a signature" |
| `internal/delistd` | Runs Delistd |
| `internal/mailbox` | Sorts the shared inbox by person |
| `internal/brokers` | Delistd's broker lists and who is contacted |
| `internal/testmail` | A fake Gmail account for the tests |

Run all tests, with the real Delistd and the fake Gmail account:

```
docker build --target test .
```

`internal/web/checklist_test.go` proves the rules that matter most: no email without a signature, never more than the daily limits, never the same broker twice.

To move to a newer Delistd, run `scripts/update-delistd.sh v3.11.0` and then the tests. This updates the program and the broker lists together.
