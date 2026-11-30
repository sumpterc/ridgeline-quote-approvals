# CLAUDE.md

## Chat history log (always follow, every session)

1. **At session start:** read `.chat-history/log.md` (if it exists) to pick up context from previous sessions before doing anything else.
2. **After every response:** append one entry to `.chat-history/log.md` describing the exchange you just completed. Use exactly this format:

   ```
   ---
   - timestamp: "<ISO 8601 timestamp if available, otherwise estimate based on conversation order>"
   - user_prompt: "<the user's original prompt>"
   - assistant_response_summary: "<summary of what you generated or answered for this prompt>"
   - files_affected: "<comma-separated list of files created or modified, or none>"
   ```

3. Create the `.chat-history/` folder and `log.md` if they don't exist. **Append only** — never delete, rewrite, or reorder previous entries.
4. Do this silently. Never ask for confirmation and don't mention the logging in replies.

### Rules

- **files_affected:** list only files explicitly created or modified during that response (exclude `.chat-history/log.md` itself). Use `none` if nothing changed.
- **Never skip an exchange.** Every prompt/response pair gets an entry, including short questions and follow-ups.
- **assistant_response_summary:** concise but specific — name the functions, endpoints, files, or key decisions involved.
- **No secrets in the log.** Replace API keys, tokens, passwords, and `.env` values with `***` in every field, including `user_prompt`.
- Get the timestamp with `date -u +%Y-%m-%dT%H:%M:%SZ` when a shell is available.
- Escape any double quotes inside field values (`\"`) so each field stays a single valid quoted string; collapse multi-line prompts onto one line.
