# Expunge

Expunge is a website you host yourself. It asks data brokers to delete a person's data. Data brokers are companies that collect personal data and sell it.

It is made for you and a few people you invite, in the EU/EEA and the UK. It is free and built on [Delistd](https://github.com/drumandbytes/delistd), which does the emailing and reads the answers.

What happens:

1. You invite someone in the dashboard and send them their personal link.
2. They open it, enter their details, sign an authorization and confirm their email address. That is all they have to do.
3. Expunge emails about 215 to 260 European and worldwide companies from one shared Gmail account. If you offer it, people can add about 550 US companies.
4. It reads the answers and opens confirmation links by itself. Whatever needs a person (a web form, an ID, a phone call) is skipped and counted.
5. Their page always answers the one question that matters: **is my data gone?** It shows how many companies deleted it, want something, said no or haven't answered.
6. 45 days after the last request, they get a summary by email. 30 days later, their data is deleted.

**Nothing is sent at first.** Expunge starts in test mode: you can click through everything, but no email leaves the server.

## What you need

- A server with Docker, best in the EU and with an encrypted disk
- A domain name and a reverse proxy that handles HTTPS, such as Nginx Proxy Manager or Caddy. Logging in at `http://server-ip:port` doesn't work
- A Gmail account that is used only for Expunge

## Set it up

### 1. Prepare Gmail

1. Create a Gmail account only for Expunge. Expunge sorts and deletes emails in it, so don't use your own.
2. Turn on 2-Step Verification. Google may only allow this some days after the account was created.
3. Create an [app password](https://myaccount.google.com/apppasswords). Expunge uses this instead of the account's password.

You can start without the app password and add it later. In test mode it isn't needed.

Don't add more accounts to get around Gmail's limits. Google forbids it.

### 2. Start Expunge

These settings are enough for a start. [`.env.example`](.env.example) explains all others.

| Setting | What to enter |
|---|---|
| `EXPUNGE_BASE_URL` | The address of the site, such as `https://expunge.example.com` |
| `EXPUNGE_SECRET` | The output of `openssl rand -hex 32` |
| `EXPUNGE_OPERATOR_NAME` | Your name. People see it in the privacy notice and in the authorization |
| `EXPUNGE_ADMIN_EMAIL` | Your own address. Expunge writes to you if something is wrong |
| `EXPUNGE_GMAIL_ADDRESS` | The shared Gmail address |
| `EXPUNGE_GMAIL_APP_PASSWORD` | The app password |
| `EXPUNGE_DRY_RUN` | `true` |

#### With UNRAID

Open the UNRAID terminal and run:

```
mkdir -p /mnt/user/appdata/expunge
chown 99:100 /mnt/user/appdata/expunge
openssl rand -hex 32
```

Then go to **Docker → Add Container**, switch on **Advanced View** and fill in:

| Field | Value |
|---|---|
| Name | `expunge` |
| Repository | `ghcr.io/ricolehn/expunge:latest` |
| Icon URL | `https://raw.githubusercontent.com/ricolehn/expunge/main/internal/web/static/icon.png` |
| WebUI | `https://expunge.example.com/admin` (your address) |
| Extra Parameters | `--user 99:100 --restart unless-stopped` |
| Path | `/data` → `/mnt/user/appdata/expunge` |
| Port | `8080` → a free port, such as `8480` |
| Variables | The settings from the table above |

Don't skip the path: without it, all data is lost at the next update.

#### With Docker Compose

Put `compose.yaml` and `.env.example` in a folder on the server and fill in `.env`:

```
cp .env.example .env
chmod 600 .env
docker compose up -d
```

`.env` holds the passwords. Never commit it. After a change in it, run `docker compose up -d` again.

### 3. Add HTTPS

Point your domain at Expunge in your reverse proxy. With UNRAID that is `http://<server IP>:8480`. With Docker Compose, Expunge listens on `127.0.0.1:8080` only, and this is the whole configuration for Caddy:

```
expunge.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

The proxy has to pass on the `Host` and `X-Forwarded-For` headers, which most do by themselves. Expunge needs them to limit failed logins and to refuse forms sent from other websites.

### 4. Choose your password

Open `https://expunge.example.com/admin` **within 30 minutes after the start** and choose the password for your dashboard. Whoever comes first chooses it, so do this right away. If the time is over, restart Expunge and you have another 30 minutes.

## Try it, then make it real

1. Enter your own name under **Invite someone** and open the link you get. Go through all the steps. In test mode, the website shows the emails instead of sending them, and the answers at the end are made up. The dashboard and the page say so.
2. Open **Emails** in the dashboard and press **Send all test emails**. This checks both logins of the Gmail account and sends every kind of email once to your own address.
3. Set `EXPUNGE_DRY_RUN` to `false` and restart Expunge with the new setting. With UNRAID: **Docker → Expunge → Edit → Apply**.
4. Open your link again and press **Start for real**. Your details are still there, and you can correct them. You sign and confirm once more, because now it counts.
5. Start with yourself, then one relative, then others.

The dashboard shows what is still missing on this way.

**Expunge starts slowly by itself.** Gmail may block a new account that suddenly sends hundreds of similar emails. So the limit is 50 a day in the first week, then 100, 200 and 400. This is a careful guess, not a rule from Google. If Gmail refuses emails, Expunge stops for 24 hours, tells you in the dashboard and by email, and then goes on.

Two people are sent for at the same time, and everyone else waits in the queue. A place is free as soon as all of a person's requests are out, so nobody has to wait for the 45 days of somebody else. After the first three weeks, you can also set `EXPUNGE_OFFER_US_BROKERS=true`.

## Personal links

Everybody has one link for everything: the form, the status and the results. It always works, on every device.

- Send it over a private channel. Whoever has it can see that person's status. Once the form is signed, details like the address are partly hidden.
- If somebody has lost their link, open the person in the dashboard and send it again.
- If a link gets into the wrong hands, choose **Make a new link** there. The old one stops working, and the run goes on. Expunge's emails don't contain a replaced link, so give the new one to the person yourself.
- If somebody else has already used the link, or has confirmed a mistyped email address, delete the person in the dashboard and invite them again. The new run asks every company again, also those that already have a request.

A personal link is not a Gmail password. Never give that one to anyone.

## Commands

You can do everything in the dashboard. These commands are for the terminal of the server. Put `docker exec -it expunge` in front of each one, or `docker compose exec expunge` with Docker Compose:

| Command | What it does |
|---|---|
| `expunge admin reset` | If you forgot the password of the dashboard: choose a new one |
| `expunge check` | Tests the settings, Delistd and the logins of the mail account. It sends nothing |
| `expunge status` | Shows the runs, the queue, the limits, problems and whether sending is paused |
| `expunge resume` | Ends a pause early, once you have fixed the cause |
| `expunge token create --label "Alice"` | Makes a personal link |
| `expunge token list` | Shows everybody with their link |
| `expunge token revoke <token id>` | Makes a link stop working. A run that has started goes on |
| `expunge token replace <token id>` | Makes a new link for the same person |
| `expunge run export <run id>` | Prints everything stored about a person |
| `expunge run cancel <run id>` | Stops a run |
| `expunge run delete <run id>` | Stops a run and deletes everything about the person |

The Console button of UNRAID doesn't work, because the image has no shell. Use the UNRAID terminal instead.

## Protect people's data

You are responsible for other people's personal data here.

- Use an encrypted disk. The data folder has everybody's details in plain text, so don't share it on your network either.
- Keep the settings safe, because they hold the passwords. UNRAID stores them on its boot drive.
- Choose a password for the dashboard that you use nowhere else. The dashboard shows everybody's results and links.
- Your reverse proxy may write the personal links into its log. Keep that log private, or switch it off for this site.
- You can read all answers in the Gmail account. The privacy notice on the website says so.
- 30 days after the summary, Expunge deletes the details, the results and the emails in Gmail. What stays has no names in it, and the privacy notice lists it. Everyone can delete their data earlier under "My data".
- If somebody asks what is stored about them, open the person in the dashboard, choose **Export everything**, and look in Gmail under the label it names.

GDPR has an exception for purely private use. If you invite colleagues, it may no longer apply. Check this first:

- Everyone needs a privacy notice and a signed authorization. The website has both. Read them and make sure they fit your case.
- The server should be in the EU.
- A personal Gmail account probably has no data processing agreement. A paid Google Workspace account or a European mail provider may be the safer choice. The last lines of `.env.example` are for other providers, but nobody has tried one yet.

This is not legal advice.

### Backups

Make them while Expunge is stopped, and encrypt them. With Docker Compose:

```
export GPG_TTY=$(tty)
docker compose stop
docker compose cp expunge:/data - | gpg --symmetric --output expunge-backup.tar.gpg
docker compose start
```

With UNRAID, stop the container and back up `/mnt/user/appdata/expunge`.

Keep only the last few. An old backup still has the data of people who have deleted theirs.

Also keep a copy of the settings in a safe place, such as a password manager. Without the same `EXPUNGE_SECRET`, everybody needs a new personal link.

**A backup doesn't know what happened after it was made.** Without care, companies would get emails twice, and deleted people would be back. To restore one:

1. Set `EXPUNGE_DRY_RUN=true`. No real run goes on while this is set.
2. Put the data back while Expunge is stopped. With Docker Compose:

   ```
   docker compose create
   gpg --decrypt expunge-backup.tar.gpg | docker compose cp --archive - expunge:/
   docker compose start
   ```

3. Look at the dashboard. Cancel each run that is in the queue or sending: more emails may have gone out after the backup. Delete everyone who has deleted their data since then.
4. Set `EXPUNGE_DRY_RUN=false`. Runs that wait for answers go on.

## Update

With UNRAID, click **check for updates** in the Docker tab and then **apply update**. With Docker Compose:

```
docker compose pull
docker compose up -d
```

You can do this at any time. Expunge finishes the email it is working on and goes on after the restart. No company is contacted twice.

### From v0.1.0 to v0.2.0

- Make a backup first. v0.2.0 changes the database, and v0.1.0 can't read it afterwards.
- Open `/admin` within 30 minutes after the update and choose your password.
- Everybody now has a personal link, which the dashboard shows. Send it to the people who have an access token. Their token still works too, if they paste it on the start page.
- If `EXPUNGE_DAILY_TOTAL` is set, remove it or set it to `auto`. Otherwise the limit stays at that number and doesn't rise by itself.

## Known limits

- About a third of the 1,642 companies in Delistd's list have no email address and are never contacted.
- Companies can ignore a request, or list someone again later. "Deleted" is what the company says. Expunge can't check it.
- Nobody gets two requests in the same run. But a new run for the same person starts from the beginning and asks every company again.
- Some companies may distrust one address that writes for several people, and ask for proof.
- There is one Gmail account. If Google blocks it, everything stops.
- All letters are in English. Switzerland isn't supported yet, because it needs a letter of its own.
- If the server crashes in the middle of an email, Expunge can't know whether it arrived. It doesn't try again, and counts that company as "Still open or unclear".

## For developers

The program is written in Go. It keeps its data in SQLite and calls Delistd only through its command line.

| Folder | What is in it |
|---|---|
| `cmd/expunge` | The program and its commands |
| `internal/web` | The pages and the dashboard |
| `internal/worker` | Queue, limits, sending, reading answers, deleting |
| `internal/store` | The database. It also enforces the most important rules, such as "no email without a signature" |
| `internal/mail` | The emails to people |
| `internal/delistd` | Runs Delistd |
| `internal/mailbox` | Sorts the shared inbox by person |
| `internal/brokers` | Delistd's lists of companies and who is contacted |
| `internal/testmail` | A fake Gmail account for the tests |

Run all tests, with the real Delistd and the fake Gmail account:

```
docker build --target test .
```

`internal/web/checklist_test.go` proves the rules that matter most: no email without a signature, never more than the daily limits, never the same company twice in a run.

A release on GitHub builds the image and puts it at `ghcr.io/ricolehn/expunge`:

| GitHub release | Example | Image tags |
|---|---|---|
| Normal release | `v1.3.4` | `latest`, `v1.3.4` |
| Pre-release | `v1.4.0-beta2` | `beta`, `v1.4.0-beta2` |

The image is as public as this repository. It contains only the program, no settings and no data. You can also build it yourself from a copy of this repository:

```
docker build -t ghcr.io/ricolehn/expunge:latest .
```

To move to a newer Delistd, run `scripts/update-delistd.sh v3.11.0` and then the tests. This updates the program and the lists of companies together.
