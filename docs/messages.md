# Messages

The server can send messages to Slack and Microsoft Teams. Both are off until they have settings.

Nothing sends messages by itself yet: this is what alerts are going to use. You can already set up a chat and see whether Sartor reaches it.

The server needs a [database](database.md) to send messages, because they wait there until they are sent.

| Variable of the server | For | |
|------------------------|-----|-|
| `SARTOR_SLACK_BOT_TOKEN` | Slack | Secret. The bot token of the app |
| `SARTOR_SLACK_CHANNEL` | Slack | Optional. The id of the channel for messages that don't name one |
| `SARTOR_TEAMS_WEBHOOK_URL` | Microsoft Teams | Secret. The URL of the workflow |

Each can also be read from a file, for example a mounted Secret: add `_FILE` to the name and set it to the path. Restart the server after a change. A wrong setting only turns off the chat it belongs to.

`GET /api/v2/integrations` shows what is set up and whether it works, and never the values. The server has to reach `slack.com`, or the host in the URL of the workflow, on port 443.

## Slack

1. [Create an app](https://api.slack.com/apps) for your workspace, and under **OAuth & Permissions** add the bot scope `chat:write`. It needs no other right.
2. Install it, and set `SARTOR_SLACK_BOT_TOKEN` to the **Bot User OAuth Token**, which starts with `xoxb-`.
3. Invite the app to each channel it should write to: `/invite @name-of-the-app`.
4. Set `SARTOR_SLACK_CHANNEL` to the id of a channel, such as `C0123456789`. It is at the end of the details of the channel. Names such as `#alerts` don't work.
5. Test it with an API key that has the role `admin` for all clusters:

```bash
curl -X POST -H "Authorization: Bearer $SARTOR_API_KEY" http://localhost:8080/api/v2/integrations/slack/test
```

The test checks the token and its right, and sends no message. It can't see whether the app is in the channel.

When something changes, Sartor changes the message it has sent. Details can follow in its thread. If Slack refuses the change, for example because somebody deleted the message, a new state such as resolved comes as a new message.

## Microsoft Teams

Sartor posts through a workflow, because Microsoft has turned off the older connectors. Their URLs, at `webhook.office.com`, are refused.

1. In Teams, open **Workflows** from the menu of the channel, and choose the template that posts to a channel when a webhook request is received.
2. Let **anyone** trigger it, and choose the channel.
3. Set `SARTOR_TEAMS_WEBHOOK_URL` to the URL that is shown at the end.
4. Add a second owner to the workflow. It belongs to a person, and stops when their account is removed.

Treat the URL like a password: whoever has it can post to the channel.

There is no test, because a workflow can only be asked to post something. `GET /api/v2/integrations/teams` shows whether the last message worked, and `Nothing was sent yet` before the first one. Some things work differently than in Slack:

- **A message can't be changed.** When the state changes, for example from firing to resolved, there is a second one.
- **There are no threads.** Details that would be in one are left out.
- **There is one channel for each workflow**, and one workflow for Sartor.
- **A message counts as sent when the workflow has accepted it.** Look at the run history of the workflow if it doesn't show up in the channel.

## When a message can't be sent

- **The service doesn't answer or is too busy:** Sartor tries again 9 times within a day, after 10 seconds at first and 8 hours at last. If the service says how long to wait, Sartor waits at least that long with all messages to it.
- **The service refuses the token, the URL or the message:** Sartor gives up at once, because trying again wouldn't help.
- **A second destination,** if there is one, gets the message after 5 minutes, or at once after a refusal. That is also so for a new state, such as firing again, of a message that the first one already has. The first one is still tried, so both can get it. Who got a message there also gets what follows.
- **After more than an hour,** the message says that it is late.

When the server is stopped, it finishes the requests it has started. A message can still come twice if the server crashes, or the connection breaks, right after it was sent.

If the destination of a message changes after it was sent, there is a new message at the new one.

Sartor sends at most one message a second to a channel of Slack, and one every 12 seconds to Teams, because a workflow can only post 25 in 5 minutes. That is for all servers with the same database together. Long texts are shortened, and the message says what is missing. Links are kept.

`GET /api/v2/messages` shows what was sent, what waits and what went wrong. It needs the role `admin` for all clusters:

```bash
curl -H "Authorization: Bearer $SARTOR_API_KEY" "http://localhost:8080/api/v2/messages?state=failed"
```

Finished messages are kept for 30 days, and longer while their alert is firing.
