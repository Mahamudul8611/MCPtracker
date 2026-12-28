# Chats

MCPTracker 4.6.0 and later has a **Chats** page, at the top of the left menu. You can talk to the open models on your computer or to Claude, in one place, and keep every conversation.

![New chat](images/chats/new-chat.png)

## Start a chat

1. Click **Chats**, then **New**.
2. Pick a model with the button on the right, under the message box.
3. Type a message and press **Enter**. **Shift+Enter** makes a new line.

The answer appears while the model writes it. The square button stops it. You can open another page or reload while it writes: the answer is finished on the server and is there when you come back.

![A conversation](images/chats/conversation.png)

Under an answer you can copy it or press **Try again**. Try again uses the model that is picked at that moment, so it is also a quick way to compare two models.

## Pick a model

<img src="images/chats/model-menu.png" alt="The model menu" width="400">

| Group | What you need | Where your text goes |
|---|---|---|
| **On this device** | [Ollama](https://ollama.com) and at least one model, for example `ollama pull qwen3.5:9b`. Every downloaded chat model is listed. | Stays on this device. A model marked "runs in Ollama's cloud" does not. |
| **Claude (Claude Code)** | Claude Code installed and signed in as the user that runs MCPTracker ([setup](../README.md#6-use-claude-in-ai-dispatch-with-approval-cards)). A Pro or Max plan is enough, no API key. | To Anthropic |
| **Claude API** | `ant auth login` or `ANTHROPIC_API_KEY`. Billed per use. | To Anthropic |

A group that is not ready says what is missing. You can change model in the middle of a chat. The new model gets the whole conversation so far, including its files. So if you switch from a local model to Claude, the earlier messages go to Anthropic too.

## Attach files

Press **+**, paste, or drag files into the chat: PNG, JPEG, GIF and WebP images (up to 5 MB, large ones are scaled down) and text files such as code, logs, CSV or Markdown (up to 512 KB). Up to 10 per message. PDF and Word files are not supported. For images, a local model must be able to see; not all of them can.

## Dictate

The microphone uses your browser's own speech recognition, which works in Chrome and Edge. Depending on the browser, the audio goes to its maker's servers. Browsers can block the microphone on a plain `http://192.168...` address; `http://localhost:3000` or an `https://` address works.

## Find things again

* **Recents** lists your chats. The **...** button on a chat pins, renames or deletes it.
* **Search** looks in titles and messages.
* **Projects** live here, not in the main menu. Projects you made before v4.6 are still there. Create, open or delete one on this page. Open one to see its chats or start one in it, or use the **Project** button under the message box. The model is told the project's name and description. Deleting a project keeps its chats and tasks. Tasks can belong to a project too: pick it next to **Add task**, or on the task itself.
* **Your library** collects the files you attached and the code the models wrote.

## What a chat can't do

Chats only write text. The models get no tools here: they can't run commands, open your files or browse the web. To have something done on the device, use **AI dispatch** on the Tasks page, where every command waits for your approval.

Chats are stored in the MCPTracker database (`mcptracker.sqlite`) on this device. Only the operator token can read them; agent tokens can't.

## Settings

Chats use the settings you already have: `LOCAL_URL`, `LOCAL_MODEL` (listed first), `LOCAL_NUM_CTX`, `LOCAL_THINK`, `CLAUDE_CLI_PATH`, `CLAUDE_MODEL` and `CLAUDE_TIMEOUT_MINUTES` (longest single answer).

## If something goes wrong

| You see | Do this |
|---|---|
| Ollama is not answering | Start Ollama, then open the model menu again |
| Claude Code was not found | Install it, or set `CLAUDE_CLI_PATH` in `.env` to its full path and restart |
| Claude Code asks for a login | Run `claude` once in a terminal, as the same user that runs MCPTracker, and sign in |
| The first answer takes long | The model is being loaded. It stays loaded for 30 minutes |
| A local model forgets the start of a long chat | Its context is full. Raise `LOCAL_NUM_CTX` if you have the memory, start a new chat, or pick Claude |
| No Chats in the menu | You are running an older version, or the browser cached the page. Start the 4.6.0 binary and reload |
