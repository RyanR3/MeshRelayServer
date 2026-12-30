# Channel listener counts (CHANNEL_COUNTS, 0x46)

This document specifies, for client implementers, how the server tells a phone
how many people would hear it on each of its channels right now. The phone
shows a person icon with the number on each channel, and can play a warning
tone when the user presses PTT on a channel where the number is 0.

The server code is `channel_counts.go`. `channel_counts_test.go` builds the
example bytes in section 7 and checks that they appear in this file, so the
file and the code cannot drift apart.

Introduced in v4.14.0. Older servers ignore the capability flag and never send
the packet.

Transmitting is not changed in any way. A phone may still talk on a channel
whose count is 0; the count is information only.

## 1. The capability flag

The client declares the capability in its HEARTBEAT (0x02), in the optional
flags byte after the username:

| Bit | Value | Name |
|---|---|---|
| 0 | 0x01 | low-power stream |
| 1 | 0x02 | knows the EMERGENCY channel |
| 2 | 0x04 | catalog (docs/SHARED_CHANNELS.md) |
| 3 | 0x08 | images (docs/CHANNEL_IMAGES.md) |
| 4 | **0x10** | **counts: send me CHANNEL_COUNTS** |

The server reads the flag from every heartbeat; the latest one counts. A
heartbeat without it stops the counts. Without the flag the server never sends
CHANNEL_COUNTS, and everything else it sends is unchanged. No existing packet
changes.

## 2. CHANNEL_COUNTS (0x46), server to client

Every integer is big-endian. Over a secure session (docs/SECURE_PROTOCOL.md)
the packet travels inside the secure wrapper like every other packet; the
layout below is the inner bytes.

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x46 |
| version | u8 | 1 |
| flags | u8 | bit 0 (0x01) FULL: this packet lists every channel the phone has counts for. Without it the packet is a delta: only the listed channels changed. Other bits are 0; ignore them. |
| n | u16 | number of entries |
| entries | n x 7 bytes | see below |

Each entry:

| Field | Type | Notes |
|---|---|---|
| channel | i32 | wire channel number |
| count | u16 | how many OTHER signed-in phones would hear this phone if it talked on the channel now. Never includes the phone itself. Saturates at 65535. |
| chFlags | u8 | bit 0 (0x01) RADIO: an LMR radio or a Zello channel would carry this phone's talk, so somebody may hear it even when count is 0. Bit 1 (0x02) CONSOLE: at least one dispatch console hears the channel. Other bits are 0; ignore them. |

Bytes after the n entries are ignored (room for later fields).

A FULL packet replaces the phone's whole set: a channel the phone had a count
for that is not in it has no count now (show nothing for it, not 0). A delta
changes only the channels it lists.

A client may keep the last count of a channel a FULL left out for a few
seconds (the Android app keeps it 10 seconds), so that switching away from a
shared channel and straight back knows the number before the server's answer
to the new JOIN arrives. It should forget it at once when a FULL received
after it sent a JOIN for that channel still leaves it out, and with the
connection. The tuned channel is always the first entry of a FULL that lists
it, so a FULL whose first entry is the channel the phone was on before its
last JOIN was made before the server saw that JOIN and says nothing about the
channel joined since.

**Size.** A phone gets counts for at most **150 channels**, so a FULL packet is
at most 5 + 150 x 7 = 1,055 bytes and always one datagram. A delta also
carries at most 150 entries; more changes wait for the next packet.

## 3. Which channels a phone gets counts for

In this order, the first 150:

1. the channel it is tuned to,
2. the channels it always-listens to (its MONITOR_CHANNELS list, 0x12),
3. its agency's talkgroups (the agency's channel count, as in CHANNEL_NAMES),
4. ad-hoc groups it is in,
5. its agency's mutual-aid channels,
6. the LMR bridges announced to it,
7. the Zello channels announced to it.

Shared channels (25000-29999): only those it is tuned to or always-listens to,
and only while the channel reaches its agency. The server is not told which
other shared channels the phone keeps in its list, so those have no count. A
shared channel the agency has no rights to never gets a count.

The EMERGENCY channel (99) is listen-only and never has a count.

An LMR bridge's gateway login gets its own bridge channel only (gateway apps do
not set the flag anyway).

## 4. What is counted

The count for channel C, sent to phone R, is the number of signed-in phones
other than R that the server would relay R's audio on C to right now, using
the same rules the relay uses:

* **Agency talkgroup:** R's agency's phones tuned to C, plus its phones
  always-listening to C. Other agencies never.
* **Mutual-aid channel:** the phones of every agency on the link, tuned to C or
  always-listening to it.
* **Shared channel:** the phones of every agency the channel reaches (owner,
  agencies it is shared with, or every agency when shared with all) that are
  tuned to it or always-listening to it. An agency without listen rights is
  never counted.
* **LMR bridge or Zello channel:** the phones of the agencies the bridge or
  mapping reaches, tuned or always-listening.
* **Ad-hoc group:** the group's members (of every agency) that are tuned to C
  or always-listening to it. A member that is neither hears nothing of the
  group and is not counted, and neither is a unit that listens to the number
  without being a member. A phone that is not a member is told 0.

Never counted:

* R itself;
* an LMR gateway login (it is a radio, see RADIO) and a paused bridge's
  gateway;
* a dispatch console (see CONSOLE);
* a disabled account, a guest whose inviter is disabled, and an invited guest
  past its expiry (these are normally signed out at once; the count does not
  wait for that).

The count is who would hear R's talk, whether or not R may talk there. On a
listen-only channel the number still says how many phones are listening, and
the server still refuses R's talk as before.

**RADIO** is set only when R's own talk would actually go out over a radio
under the current rules:

* the channel's LMR gateway is online, not paused, and R may transmit on the
  bridge (its transmit rule and guest rule);
* a shared channel with a linked radio, only when the link carries R's talk:
  transmitting over the radio is switched on, R may talk on the shared
  channel, and the gateway is online on its bridge channel and not paused;
* a Zello channel whose Zello session is up and whose mapping lets R transmit.

**CONSOLE** is set when a dispatch console is tuned to or monitoring the
channel and would hear R's talk (on a shared channel, a console that keeps it).

## 5. When it is sent

* **Subscription:** the first heartbeat with flag 0x10 is answered as usual and
  followed at once by a FULL packet.
* **New sign-in:** the first JOIN of a new sign-in of a phone that already
  declared the flag is followed by a FULL packet.
* **The phone's own JOIN** (a channel switch, or the same channel again):
  answered at once, right behind the JOIN's other replies, with what the
  phone is owed: a FULL when its channel list changed (the tuned channel
  always comes first, and a shared channel is listed only while tuned or
  always-listened to, so a switch nearly always changes it), else a delta of
  the channels that changed, else nothing. This is not held by the 3-second
  gap below, and a low-power phone gets it at once too (it has just sent the
  JOIN). The phone therefore knows the count of the channel it just
  selected before the user can key up.
* **Channel list changes** (always-listen list, tuned shared channel, agency
  channel count, mutual-aid links, bridges, groups): a FULL packet.
* **Counts change:** a delta with the channels that changed.

Coalescing: a phone gets **at most one packet every 3 seconds** (its own
JOIN's answer aside). Changes in between are merged into the next packet. A
JOIN changes other phones' counts too; those follow this gap and the
debounce below like any other change.

Debounce: a count that goes **up**, or a flag that is set, is sent at the next
opportunity. A count that goes **down**, or a flag that clears, is held for
**6 seconds** first; if it comes back meanwhile nothing is sent. A phone that
briefly reconnects or switches channel therefore does not make other phones'
numbers flap. A drop therefore shows 6 to 9 seconds late.

**Low-power phones** (heartbeat flag 0x01): the server never sends counts on
their own, so counts never wake the phone. Changes wait until the server sends
the phone something anyway (its keepalive ping, roughly every 15 to 25 seconds
while idle, a roster update, audio, any other packet) and go out right behind
that packet. An idle low-power phone's counts are therefore up to about 20
seconds old. The FULL packet on subscription and on a new sign-in, and the
answer to the phone's own JOIN, are sent at once (the phone has just sent a
packet and is awake).

The server works counts out from the events that change them (JOIN, leave,
always-listen list, a console tuning, a configuration change, a gateway or
Zello session coming or going), never per audio frame, with a full recheck
every 30 seconds as a safety net.

## 6. Privacy

The packet carries numbers only, never names or agencies. The names behind one
channel's number are a separate question that a phone has to ask
(docs/CHANNEL_MEMBERS.md).

Shared channels and LMR bridges shared with many agencies deliberately do not
merge rosters across agencies (docs/SHARED_CHANNELS.md). A count across
agencies is new information: "N people, from whichever agencies, are on this
channel". That is what was asked for; this packet reveals nothing else about
those people.

Guest-event agencies and invited guests get counts like any phone (numbers
only). They see only channels they already have.

The dispatch console shows the same number on its channel rows ("N
listening", plus "+ radio" when a radio gateway or Zello session is on it),
counted the same way with no phone left out.

## 7. Examples

FULL with two channels: talkgroup 0 with 3 listeners, shared channel 25000
(0x61A8) with 1 listener, RADIO and CONSOLE set:

```
46 01 01 00 02 00 00 00 00 00 03 00 00 00 61 a8 00 01 03
```

Delta, one channel: LMR channel 100 (0x64) with nobody listening but a radio
that would carry the talk:

```
46 01 00 00 01 00 00 00 64 00 00 01
```

FULL with no channels (the phone has no counts):

```
46 01 01 00 00
```

Delta, mutual-aid channel 51 (0x33), count saturated at 65535, CONSOLE set:

```
46 01 00 00 01 00 00 00 33 ff ff 02
```
