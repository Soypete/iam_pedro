**About the moderation helper bot in $channels**

- A bot reviews messages posted in $channels and flags some of them to a moderator in a private channel.
- A person makes every decision. The bot never deletes, times out, kicks or bans anyone, and it never messages you.
- If a message suggests someone may be at risk of harming themselves, the server owner is told quickly, so a person can decide how to reach out.
- What is kept: for a flagged message, its text is kept until a moderator decides, plus $retention_days days. The bot then removes the database text and the excerpt on its review card; failed card edits are reported and retried. Decisions, ids, and scores are kept. For every other message, only ids and scores are kept, never the text.
- Message text goes only to the server owner's own computer and model server. It is not sent to any outside service, and it is not used to train a model.
- Questions or concerns: message a moderator.
