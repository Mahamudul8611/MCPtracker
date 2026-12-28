# Connect two devices

Two devices that run MCPTracker can send each other messages and requests from the **NLIP agents** page. For example, your Windows PC can ask your Raspberry Pi for its status. Nothing private is answered until the owner of the receiving device approves it.

Setup takes six steps. This guide uses these names and example addresses; replace the addresses with your own:

| | In this guide | Example address |
| --- | --- | --- |
| **Sender**: the device that asks | Windows PC | `http://192.168.0.101:3000` |
| **Receiver**: the device that answers | Raspberry Pi | `https://192.168.0.103:3000` |

Three rules prevent most problems:

1. **The token comes from the receiver.** Create it on the device you want to send *to*, then paste it on the sender.
2. **Use the receiver's IP address, never `localhost`.** `localhost` always means "this same device".
3. **Match `http` or `https` to the receiver**, not to the device you are typing on.

## Before you start

- Both devices run MCPTracker 4.7 or newer. (4.5.3 works too, but some texts differ.) The [README](../README.md#setup) explains how to install it.
- Both devices are on the same home or office network.
- You can open the dashboard on both devices. If it asks for an access token, see [Your access token](../README.md#3-your-access-token).

## Step 1. Start MCPTracker on both devices

**Windows:** open PowerShell in the MCPTracker folder, run this, and leave the window open:

```powershell
.\mcptracker-windows-amd64.exe
```

**Raspberry Pi or Linux, installed as a service:** it is already running. Check with:

```bash
sudo systemctl status mcptracker
```

**Is it `http` or `https`?** Look at the start-up line that says `running on`:

- `running on http://127.0.0.1:3000` means **only this device can connect**. This is the default from version 4.7 on. Open the device to your network first, as shown below.
- `running on http://0.0.0.0:3000` means the address starts with `http://`.
- `running on https://0.0.0.0:3000` means the address starts with `https://`. A first install with `deploy/install.sh` turns `https` on.

For the service, find that line with `sudo journalctl -u mcptracker | grep "running on"`. If there are several, the last one counts.

`0.0.0.0` means "reachable at every address of this device". Don't type it as an address.

**Open a device to your network.** The *receiver* needs this. For sending in both directions, do it on both.

- **Raspberry Pi or Linux service:** in the MCPTracker source folder, run `sudo sh deploy/install.sh --no-groups --network`.
- **Windows, or started by hand:** open the file `.env` in the MCPTracker folder with Notepad. If there is none, create it and save it as `.env`, without `.txt` at the end. Add this line, save, and restart MCPTracker:

  ```ini
  HOST=0.0.0.0
  ```

  Add a second line `TLS_SELF_SIGNED=1` to use `https`, which keeps your token private on a network you share.

## Step 2. Find the receiver's address

Run this on the receiver:

| Receiver | Command | What to look for |
| --- | --- | --- |
| Windows | `ipconfig` | **IPv4 Address** of your Wi-Fi or Ethernet, such as `192.168.0.101` |
| Raspberry Pi or Linux | `hostname -I` | The first address, such as `192.168.0.103` |

The full address has four parts: `http` or `https`, the IP address, the port, and `/nlip`. For the example Pi:

```text
https://192.168.0.103:3000/nlip
```

**Check it before you go on.** On the *sender*, open the address in a browser with `/api/health` in place of `/nlip`, for example `https://192.168.0.103:3000/api/health`. A line of text that contains `"version"` means the devices can reach each other. With `https`, the browser first warns about the certificate; that is expected, and you can continue to the page.

If the page doesn't load, see [The other device can't be reached](#the-other-device-cant-be-reached).

## Step 3. On the receiver, create a token

1. Open the receiver's dashboard and click **NLIP agents**.
2. Under **Agent access**, type a name for the sender, such as `windows-pc`. Leave **NLIP** ticked.
3. Click **Create token**.
4. Copy the whole token, which starts with `mcpt_`. It is shown only once. If **Copy** does nothing, select the token and press Ctrl+C.

![The Agent access box after creating a token named windows-pc](images/connect/create-token.png)

Treat the token like a password, and keep it out of screenshots. If you lose it, create a new one and revoke the old one.

## Step 4. On the sender, connect to the receiver

1. Open the sender's dashboard and click **NLIP agents**.
2. In the first list, choose **Custom URL…**.
3. Type the receiver's address from step 2, including `/nlip`.
4. Paste the token from step 3.
5. Click **Discover**.

![Custom URL chosen, with the receiver's address and the token filled in](images/connect/address-and-token.png)

**If the receiver uses `https`**, a window called **Trust this device?** opens the first time:

![The Trust this device window with the certificate fingerprint](images/connect/trust-certificate.png)

Open **NLIP agents** on the *receiver's own screen* and find the same groups of letters and numbers near the top:

![The receiver's own fingerprint on its NLIP agents page](images/connect/own-fingerprint.png)

If every group matches, click **It matches, trust it** on the sender. If any group differs, click **Cancel**.

The receiver should now show **Online**. Every device first appears as `MCPTRACKER` with its version, so click **Save** and give it a name you will recognise, such as `Raspberry Pi`.

## Step 5. Send a test message

On the sender, with the receiver selected, type this and click **Send**:

```text
show system status
```

The answer appears straight away, with **HTTP 200** beside it. The devices are connected.

![The receiver is Online and has answered show system status](images/connect/online-and-reply.png)

## Step 6. Approve a request

Most other requests wait for a person at the receiver. Try it:

1. Keep the receiver's dashboard open.
2. On the sender, send `list docker containers`.
3. On the receiver, a card appears at the top of the page. Click **Approve** within 45 seconds. After that, the request is refused automatically.

![The approval card on the receiver, with Approve and Deny](images/connect/approve-request.png)

The answer then appears on the sender. If Docker isn't installed on the receiver, the answer says that no containers were found. The connection still works.

## To send in the other direction

A connection works one way. To let the Raspberry Pi send to the Windows PC as well, repeat steps 2 to 6 with the roles swapped:

- Create the token on the **Windows PC**.
- On the **Raspberry Pi**, enter the Windows PC's address. It uses `http` in this example: `http://192.168.0.101:3000/nlip`.

There is no certificate window for an `http` address.

## What you can ask

These are the results with the default setting, **Ask before host actions**:

| Message | What happens on the receiver |
| --- | --- |
| Mentions status, health, uptime, CPU, memory or disk | Answered at once with a one-line device summary |
| Mentions Docker or containers, pods or Kubernetes, VMs or virtual machines | Waits for **Approve**, then lists them |
| Anything else, such as `hello` or a question | Waits for **Approve**, then the receiver's local AI model answers |

- The local AI model needs [Ollama](LOCAL-MODEL.md) installed on the **receiver**. An answer can take up to 3 minutes.
- Messages from another device never run commands. `sudo system status` is read as ordinary text, not run with `sudo`.
- To be asked about every request, set **Inbound requests** on the receiver to **Ask for every request**. **Approve automatically** removes the check, so avoid it unless you trust every connected device.

## Fix a problem

| What you see on the sender | Cause | Fix |
| --- | --- | --- |
| **HTTP 401**, `Unauthorized`, or **Offline** after Discover | The token is missing, wrong or revoked, or was created on the sender | Create a new token on the **receiver**. Paste it over the saved one and click **Discover** |
| `server gave HTTP response to HTTPS client` | You typed `https`, but the receiver uses `http` | Use `http://` |
| **HTTP 400**, `Client sent an HTTP request to an HTTPS server` | You typed `http`, but the receiver uses `https` | Use `https://` |
| `connection refused` | MCPTracker isn't running there, it only listens to its own device (`127.0.0.1`), the port is wrong, or you typed `localhost` | Start it, [open it to your network](#step-1-start-mcptracker-on-both-devices), and check the address from step 2 |
| `timeout`, `deadline exceeded` or `no route to host` | A firewall, a different network, or an IP address that changed | See [below](#the-other-device-cant-be-reached) |
| **Online**, but the reply is a page of code starting with `<!DOCTYPE html>` | `/nlip` is missing from the address | Add `/nlip` to the end |
| `target_url must start with http:// or https://` | The address has no `http://` or `https://` | Type the full address |
| **HTTP 403**, `denied or timed out` | Someone clicked **Deny**, or nobody clicked **Approve** within 45 seconds | Open the receiver's dashboard, then send again |
| **HTTP 403**, `not allowed to use /nlip` | The token was created without **NLIP** ticked | Create a token with **NLIP** ticked |
| `Ollama is not running` | The message needs the AI model, which isn't running on the receiver | Follow [LOCAL-MODEL.md](LOCAL-MODEL.md) on the receiver |
| **This certificate has changed** | The receiver was reinstalled, or another machine is using its address | Compare the fingerprint again. If you changed nothing there, click **Cancel** |

A saved agent's address can't be edited. To correct one, choose **Custom URL…** and enter the right address, then remove the wrong entry with the bin button.

**No approval card on the receiver?** The request may not need approval (see [What you can ask](#what-you-can-ask)), or it never arrived. Check the reply on the sender: a 400, 401 or connection error means it was stopped before the approval step.

### The other device can't be reached

1. Check that MCPTracker is running on the receiver, that its own browser opens the dashboard, and that its start-up line does not say `127.0.0.1` (step 1).
2. Check that both devices are on the same network. Guest Wi-Fi often blocks devices from seeing each other.
3. Run step 2 again. A router can give a device a new IP address. Reserving the address in the router's settings prevents this.
4. Test the connection from a Windows sender in PowerShell. `TcpTestSucceeded : True` means the port is open:

   ```powershell
   Test-NetConnection 192.168.0.103 -Port 3000
   ```

5. If the receiver is **Windows**, its firewall may be blocking the connection. Set the network to **Private** in Windows network settings. Then open PowerShell as administrator on that PC and run:

   ```powershell
   New-NetFirewallRule -DisplayName "MCPTracker" -Direction Inbound -Protocol TCP -LocalPort 3000 -Action Allow -Profile Private
   ```

   If it is still blocked, open **Allow an app through Windows Firewall** and make sure **Private** is ticked for MCPTracker. An earlier "block" choice overrides the new rule.

6. If the receiver is **Linux** with the `ufw` firewall turned on, run `sudo ufw allow 3000/tcp` there.

## Good to know

- **Open the dashboard by IP address.** On Windows you can use `http://192.168.0.101:3000` instead of `http://localhost:3000`. Both show the same MCPTracker. The browser asks for the access token again, because it stores the token separately for each address.
- **After a restart**, saved agents and their tokens, sessions, the **Inbound requests** setting, trusted certificates and the tokens you created are all remembered. (Before version 4.7, saved agents were forgotten.)
- **After a fresh install** with a new database, tokens created earlier no longer work. Create new ones.
- **To disconnect a device**, click **Revoke** beside its token on the receiver.
- **Plain `http` is not encrypted**, so other people on the same network could read the token. On a network you share, turn on `https`: put `TLS_SELF_SIGNED=1` in the `.env` file in the MCPTracker folder and restart. The address then starts with `https://`.

## About the certificate check

- Nothing, not even the token, is sent to an `https` device until you trust its certificate.
- Only that exact certificate is accepted afterwards, for that address and port.
- Removing the agent from the list also forgets its certificate.

## Update MCPTracker and keep your data

Your database, settings, access tokens and certificate stay in place. Only the program file is replaced. New versions are on the [Releases page](https://github.com/Mahamudul8611/MCPtracker/releases/latest).

**Updating to 4.7 from an older version?** Two things changed. If `.env` has no `HOST` line, only the device itself can connect until you [open it to your network](#step-1-start-mcptracker-on-both-devices). And a token of your own in `.env` needs at least 16 characters.

**Windows:** stop MCPTracker with Ctrl+C, download `mcptracker-windows-amd64.exe`, and copy it over the old one in the folder you run it from. Start it again from that folder:

```powershell
.\mcptracker-windows-amd64.exe
```

**Raspberry Pi or Linux (installed as a service):** get the new source, then run the installer in that folder. It downloads the matching program and checks it:

```bash
rm -rf MCPtracker-new && git clone --depth 1 https://github.com/Mahamudul8611/MCPtracker.git MCPtracker-new
cd MCPtracker-new
sudo sh deploy/install.sh --no-groups
```

It replaces the program and restarts the service. `/opt/mcptracker/.env` and the database are left as they are, and groups you added earlier are kept.
