**About the moderation helper bot in $channels**

- A bot reviews messages posted in $channels and flags some of them to a moderator in a private channel.
- When the bot is confident a message is spam or a scam, it may **time out** the sender for up to $max_timeout_hours hour(s). For other rule-breaking messages it may reply with a short **warning** that links the server rules. A moderator sees every one of these and can undo it.
- The bot never deletes messages, never kicks or bans anyone, never changes roles, and never DMs you. Anything beyond a warning or a short timeout is a person's decision.
- If a message suggests someone may be at risk of harming themselves, the bot takes no action at all: the server owner is told quickly, so a person can decide how to reach out.
- What is kept: for a flagged message, its text is kept until a moderator decides, plus $retention_days days. The bot then removes the database text and the excerpt on its review card; failed card edits are reported and retried. Decisions, ids, scores, and warning or timeout records are kept. For every other message, only ids and scores are kept, never the text.
- Message text goes only to the server owner's own computer and model server. It is not sent to any outside service, and it is not used to train a model.
- Questions, or think the bot got it wrong? Message a moderator.
