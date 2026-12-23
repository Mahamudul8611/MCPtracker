# Connect two devices

Two computers that run MCPTracker can message each other from the **NLIP agents** page. This guide uses a Windows PC and a Raspberry Pi; any two devices work the same way.

## Connect

To let device A send messages to device B:

1. On **B**, open **NLIP agents**, then **Agent access**. Type a name for A and press **Create token**. Copy the token: it is shown once.
2. On **A**, open **NLIP agents** and pick **Custom URL…**. Type B's address, for example `https://192.168.0.103:3000/nlip`, and paste the token.
3. Press **Discover**. If B uses `https://` with its own certificate, A shows B's certificate fingerprint and asks if you trust it.
4. On **B**'s own screen, open **NLIP agents**. The same fingerprint is near the top of the page. If every group matches, press **It matches, trust it** on A.

B now shows as **Online**. For messages in both directions, do the same the other way round, with a token created on A.

Use `https://` if B's address starts with `https://`, and `http://` if it starts with `http://`. A Raspberry Pi set up with `deploy/install.sh` uses `https://`.

## Send a message

Pick the agent, type a message and press **Send**.

* "show system status" is answered at once from the device itself, unless you set it to ask for every request.
* Everything else waits for the other device's owner: press **Approve** there within 45 seconds.
* Questions are answered by the other device's local model (`LOCAL_MODEL`, default `qwen3.5:9b`), so Ollama and that model must be installed **there**. The answer can take up to 3 minutes. Messages from other agents never run commands.

## About the certificate check

* Nothing, not even the token, is sent to the other device until you trust its certificate.
* The trusted fingerprint is saved in the database for that address and port, and survives restarts. Only that exact certificate is accepted afterwards.
* If the certificate changes, MCPTracker stops and asks again. That is normal after a reinstall. If nobody changed anything on the other device, press **Cancel**.
* Removing the agent from the list also forgets its certificate.
* The list of saved agents and their tokens is kept in memory only, so it is empty again after MCPTracker restarts. Discover the agent again with its token; the trusted certificate is remembered.

## Update MCPTracker and keep your data

Your database, settings, access tokens and certificate stay in place. Only the program file is replaced.

**Windows:** stop MCPTracker with Ctrl+C, unzip the new version, and copy `mcptracker-windows-amd64.exe` over the old one in the folder you run it from. Start it again from that folder:

```powershell
.\mcptracker-windows-amd64.exe
```

**Raspberry Pi or Linux (installed as a service):** unzip the new version, then in that folder:

```bash
sudo sh deploy/install.sh --no-groups
```

It replaces the program and restarts the service. `/opt/mcptracker/.env` and the database are left as they are, and groups you added earlier are kept.
