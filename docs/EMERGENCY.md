# Emergencies: who gets them and why

This document describes, for agency admins and client implementers, who an
emergency reaches on the server. The code is `emergency_channel.go` (the
caller's own agency), `emergency_cross.go` (other agencies), `floor.go`
(`handleEmergencyAlert`, the 0x26 packet) and `dispatch_command.go`
(consoles, TAK). Tests: `emergency_channel_test.go`, `emergency_test.go`,
`emergency_cross_test.go`, `radio_link_review_test.go`,
`emergency_xref_test.go` (repeated clears, stable labels, account moves,
sign-in). Code for those: `emergency_repeat.go`, `emergency_sync.go`.

## 1. In one paragraph

A unit raises an emergency (packet 0x26). Everyone in the unit's **own
agency** gets the alert and hears the unit on the agency's listen-only
**EMERGENCY channel** (99), whatever channel they are on. Since this
version, people of **another agency** get it too, as if they were in the
unit's agency, while they and the unit both have a **cross-agency channel**
on: a **mutual-aid channel** between the two agencies, or a **shared
channel** both agencies may use. Agencies with no such channel on in common
are not alarmed.

## 2. The rule, in plain words

The owner asked: "if a user has a mutual aid channel in shared channels on,
it works cross agency for emergency as if they were in the same agency."
The server reads that as follows. **If this is not what was meant, this is
the paragraph to correct.**

A phone or dispatch console of agency B gets an emergency raised by a unit
of agency A when, at that moment:

1. A and B have a **common cross-agency channel**:
   - a mutual-aid channel (50-98, or 10000-14999 with `extended_channels`)
     of an **active** mutual-aid link that both A and B are on, or
   - a shared channel (25000-29999) that is enabled and reaches both A and
     B (owner, chosen agency, or shared with every agency);
2. the **unit has it on**: it is the unit's selected channel, or in the
   unit's always-listen list;
3. the **B phone has it on**: tuned to it, or always-listening to it (for a
   shared channel: kept on the phone and tuned or listened to). A B console
   has it on when it is tuned to it or monitoring it (a shared channel must
   also be kept on the console); a console in all-call mode only when it
   monitors it, on a mutual-aid channel as on a shared channel;
4. the B phone **may hear that channel** under the existing rules, and is
   not one of the exclusions in section 5.

LMR bridges, Zello channels and ad-hoc groups are **not** cross-agency
channels for this purpose (see section 9). A shared channel with an LMR radio
linked into it **is** a shared channel and counts like any other (section 12);
the bridge's own LMR channel still does not.

"As if they were in the same agency" means the B phone then gets exactly
what an A phone gets: the alert (with the unit's position when known), its
position re-sends and its clear, and the unit's emergency audio on its own
EMERGENCY channel row, whatever channel it has selected, for as long as the
emergency is active and both stay on the common channel.

It is **kept current**: the server re-evaluates on every raise or re-send,
and within half a second after anyone joins or leaves a channel, changes an
always-listen list, a console changes channel or monitors, or a link or
shared channel changes (and every 2 seconds regardless). A B phone that
tunes to the common channel mid-emergency is alerted then; one that leaves
it gets a clear, so its banner goes away. Its own channels are not touched.

The unit's phone going offline does not end anything: the unit's channels
are remembered as they were, and the emergency stays up until it is cleared
or times out (section 6). Its account being moved to another agency,
deleted or disabled does end it (section 6).

## 3. Who gets what

| Who | Alert (0x26) | Emergency audio | Why |
|---|---|---|---|
| Phones of the unit's own agency | yes | yes, on its EMERGENCY row | unchanged |
| Phones of another agency **with** a common channel on (section 2) | yes, the unit named `callsign [Agency]` | yes, on their own EMERGENCY row | new |
| Phones of another agency **without** one | no | no | unchanged |
| The unit's agency's consoles; super admin consoles | yes | yes | unchanged |
| Consoles of another agency with the common channel on | yes, on their own agency's row, marked as from another agency | yes, on their own EMERGENCY row | new |
| Consoles of another agency without it | no | no | unchanged |
| TAK (911 alert) | the unit's agency's TAK link, and the master TAK when that agency shares it | | unchanged: never another agency's TAK server |
| LMR bridges | only the bridge the unit's agency picked for emergencies, within that bridge's transmit policy | | unchanged: another agency's bridge is never keyed, and never through a shared channel's radio link (section 12) |
| Gateway logins (LMR bridge accounts, the Pi bridge), paused gateways | no | no | never |

Nobody talks back on an EMERGENCY channel (unchanged), and an emergency gives
no one talk rights on any channel.

## 4. How a foreign unit is named

Callsigns are unique within an agency only, and the apps treat an alert
whose user is their own callsign as their **own** emergency. A unit of
another agency is therefore always named:

    callsign [Agency name]

for example `Medic1 [Example Fire]`, in the alert, its re-sends, its clear
and the talker name of its audio, on phones and consoles alike.

* Square brackets, not the roster's `callsign (Agency)`: the published
  Android app drops audio from a talker named `<own callsign> (` (its own
  radio gateway's form), and the server reads `callsign (Agency)` back as a
  local user in some lookups. Nothing parses the bracket form back.
* When two agencies have the same name, the agency id is used instead.
* When the label is a callsign or account name in the recipient's own
  agency, the agency id is used, then a number is added, until it is not.
* The label is worked out once per recipient agency, when that agency first
  gets the emergency, and kept for the life of the emergency: renaming the
  unit's agency, or another agency taking the same name, does not change it
  (a new label means a clear and a new alert on every phone, which rings
  again and undoes a Hide). Only when the label becomes a callsign or
  account name in the recipient's agency is it worked out again (a clear of
  the old label, a set of the new). The next emergency uses the names of
  its time.
* Control and formatting characters are removed; the callsign part is cut
  to 48 characters and the agency part to 40; brackets inside an agency
  name become parentheses.

## 5. Never delivered to

* a phone of the unit's agency through this path (it already gets it);
* an LMR bridge's gateway login or a paused gateway;
* a disabled account (also one disabled by its inviter, or an orphaned
  guest), or a guest whose invitation has expired; a guest who may hear the
  channel otherwise gets it, like any phone;
* a phone of an agency the shared channel does not reach, or whose
  mutual-aid link is not active (inactive links, removed agencies);
* a super admin console through this path (it already hears every agency's
  EMERGENCY channel).

The server has no agency-level "disabled" or "suspended" state to check.

## 6. Clearing

The emergency is cleared, for its own agency and for every other-agency
recipient, by:

* the unit itself;
* a supervisor (admin) **of the unit's agency** from a phone on the unit's
  channel (unchanged rule);
* the unit's agency admin, or the super admin, on the dashboard;
* the server after 30 minutes without audio or a re-send;
* the server, for an emergency whose phone is gone (the sign-in that raised
  it has ended and its unit is offline): after 30 minutes without activity,
  as any other (the app raises it again if the phone comes back), and at
  once for the oldest of a
  login's such emergencies past `max_orphan_emergencies_per_account`
  (default 5). A raise is never refused for this, and the emergency of a
  phone that is still signed in or online is never touched;
* the server, at once, when the **account that raised it** is moved to
  another agency, deleted or disabled (also a guest cut off with the account
  that invited it). The account's phones are signed out of the old agency,
  so nothing there could clear it. It is keyed by the account that raised it,
  not the callsign: a phone of another account with the same callsign, in
  this or another agency, is not touched. A rename within the agency keeps
  it.

An emergency is always raised under the callsign record the phone is signed
in as: an alert naming `callsign (anything)` counts as that callsign's own
(it used to raise a separate emergency per label, tied to no account). One
phone (one sign-in) has at most one emergency at a time: an alert for a
second callsign at the same address, or from the sign-in that raised the
first (a callsign it has since replaced by joining another), while the first
is active, is not raised, and the phone is told why in a text. Nothing else
counts: emergencies raised by other phones of the same login (a crew or a
guest event sharing it), by sign-ins that have ended, or under callsigns
another phone has taken over never hold a phone's own emergency back.

**A phone with no place online.** A phone can be signed in without a unit
online: its JOIN was refused because its login is at
`max_sessions_per_account` or `max_units_per_account`, its agency has its
share of a nearly full server, the server is full, or its unit was taken
off while it was out of coverage. Its emergency is raised all the same: the
server makes it a unit record for the emergency, outside every ceiling,
under the callsign it sent (or, when that callsign belongs to another
account or is not allowed, under its login name, and the phone is told
which name). The unit is on the channel the alert names, so the phone hears
it, and the agency is alerted and the phone confirmed as for any unit. It
does not give the phone an ordinary place: when the emergency is cleared
the record is taken off again (unless the phone got a place meanwhile) and
the phone is told. Only when neither name can be used is the emergency not
raised, and then the phone gets a text saying so and the log says why.

These records are bounded per login: at most 3 at a time (1 for a guest
invited from the app). A further phone of that login with no unit that
raises an emergency is never refused: it is attached to the login's record
with the fewest phones, the emergency is raised (or alerted again) under
that record's name, and the phone gets its confirmation and a text saying
under which name it went out (the log says so once a minute per login).
Because the records sit outside `max_clients`, `max_units_per_account` and
`max_sessions_per_account` (so a refused phone can always raise), one login
can take the server past those limits by at most 3 units. A record goes
when the sign-in that made it ends, as before, and its emergency is then
one whose phone is gone (section 6); an attached phone that sends its
emergency again then gets a record of its own or is attached again. A clear from an attached phone does not clear the record's
emergency (it may be another person's); dispatch can.

**Raise and clear limit.** Each sign-in may change its emergency (a new
raise or a clear) 6 times at once, then once every 20 seconds; a real user
raises, perhaps clears by accident and raises again, and clears. Past the
limit a raise still goes through; a clear is refused: the emergency stays
active, the phone is sent its emergency again and a text saying when it can
clear, and dispatch or the dashboard can clear it at any time.

**Charged to the phone that sends it.** On a shared login (a crew, a guest
event) every phone may act as the login's callsigns: a phone after a
network change sends from a new sign-in before its unit has moved. So a
change is charged to the sign-in that sends it, never to the callsign it
names. A raise naming a callsign that another live phone of the login holds
(its unit is at that phone, not the same device key, and it has not missed
a heartbeat) is raised, and the log and the activity log say it came from
another phone; past the sending phone's limit such a raise is refused and
that phone is told. The phone holding the callsign may always clear an
emergency another phone raised in its name: that clear is never refused and
costs it nothing. A phone that neither raised the emergency nor holds the
callsign cannot clear it (it is told so); a supervisor account, dispatch
and the dashboard still can. Toward other
agencies, a unit's raises and clears go out at once 6 times, then once every
10 seconds (counted per sign-in that raised the emergency, so another
phone's cycles under the same callsign never use up a real unit's: a
sign-in's first raise always goes out at once with full repeats); past
that a raise reaches them at the next re-evaluation (within 2 seconds) and
a clear is sent once, without its repeats.

**Re-sends.** The apps repeat an active set every 2 s, then every 5 s, until
they see the server's copy, and again after a reconnect. A re-send goes on to
the agency's phones, its consoles, TAK and other agencies' recipients within
a budget per emergency: 3 at once, then one a second, which no app's cadence
reaches. Past it, the caller still gets its own copy (the confirmation its
app waits for) and the position the re-send carried is kept and goes out with
the next one. The first set and every clear always go out at once.
The re-sends of all emergencies raised under one login (a crew or a guest
event with many phones) also share one budget: 10 at once, then two a
second, whatever number of phones sends them; the two extra copies of a
clear (below) count against it too, and past it a clear goes out once. The
first alert of each emergency is never held back by it.

Every clear is a normal one: the agency's phones (with the repeats below),
its consoles, its TAK 911 cancel, other agencies' recipients, the EMERGENCY
channel's floor (a queued recording plays next) and any radio its audio was
keying (freed at once, not after the one-talker window).

A supervisor or admin of **another** agency cannot clear it, from a phone or
the dashboard. A phone of another agency can hide the banner on itself only.

**Clears are sent three times.** A clear is one UDP packet, and the
published apps keep an alert they never got the clear for until their own
expiry (10 minutes after the last set they got; meanwhile Busy / Out of
service still pass the channel through). So every 0x26 clear a phone gets is
sent again 1 s and 3 s after the first (three copies over 3 seconds, spaced
so one burst of loss does not take them all):

* the agency's phones, when the unit's emergency ends (not the unit's own
  callsign, not radio gateways);
* another agency's phone, when the emergency ends, when it leaves the common
  channel, or when its label has to change.

The first copy is as before (a foreign clear names channel 99; the agency's
own first clear names the unit's working channel). The repeats name channel
99. That is harmless on V4.1.0, V4.2.0, app 4.3, plugin 1.3 and the iOS
app: they remove an alert by user, and a clear for a user they no longer
know (the first copy arrived) clears every alert on the packet's channel,
and their own emergency when it is on that channel; nothing is ever raised
on 99 and a phone's own emergency is never on it. A clear never rings. Sets
are never repeated (those apps implement Hide as remove, so a repeated set
would ring a hidden alert again).

A late repeat must not clear a new emergency of the same unit (the apps
match a clear by user only). A repeat is therefore dropped when it is due if
the unit's emergency is active again (its own agency), or if that phone has
been sent a set under that label since (another agency); the check and the
send are serialised with every set, so a repeat is on the wire before a new
set or not at all. (A network that reorders two UDP packets a moment apart
could still deliver them the other way round; that was already true of a
single clear.)

**Phones that sign in during an emergency.** An alert is broadcast when it
is raised, so a phone that was out of coverage then never heard of it. The
first JOIN of each new sign-in (not a channel switch) is sent its agency's
active emergencies, once each: never its own (the app raises its own again
after a reconnect), never to a radio gateway login, and at most once per
emergency per phone every 5 minutes, so a reconnect loop does not ring again
and again. Another agency's phone is sent a set when it is new to an
emergency (section 2); the same phone on a new sign-in or address is sent it
again under the same once-per-5-minutes rule. The price: V4.1.0, V4.2.0 and
plugin 1.3 implement Hide as remove, so a phone that hid an alert rings for
it once more when it signs in again (at most once per 5 minutes; app 4.3
keeps it hidden). That is judged better than a phone that comes into
coverage never learning of an emergency. There is no periodic re-send of
active alerts: every published app would ring each hidden alert every time.
A phone offline at the clear is not told on sign-in (the repeats are over by
then); the apps drop the alert at their own 10-minute expiry.

## 7. Two emergencies at once, and the queue

**Two agencies at once.** Each agency's EMERGENCY channel, floor and queue
are its own and are never touched by the other agency's emergency. A phone
that is a recipient of another agency's emergency while **its own agency**
has emergency audio gets **its own agency's first**: foreign emergency audio
is held back from it while its own EMERGENCY channel carried audio in the
last second (a live caller or a queued replay). Its alerts arrive either
way, and the foreign audio resumes when its own channel is quiet.

**Two units of one agency.** As before, the second is recorded and replayed
after the first is cleared. The replay reaches the other-agency recipients
of the **second** unit's emergency at the time it plays (who has the common
channel on then), while that unit's emergency is still active. A recording
of a unit whose emergency was cleared before it played reaches its own
agency only.

## 8. What changed on the wire

Nothing new: no new packet type, field or flag. Exactly what is different:

* **0x26 EMERGENCY_ALERT** (server to phone) is now also sent to phones of
  other agencies (section 2). Its `user` is the label (section 4). On a set
  its `channel` is the common channel the phone has on (the app shows that
  channel's name in its banner); the position tail is unchanged. On a
  **clear** its `channel` is **99**: the published app removes an alert by
  user, and for a user it does not know (dismissed, or expired after 10
  minutes) it clears every alert on the packet's channel, its own emergency
  included; nothing is ever raised on 99.
* **Emergency audio** to those phones is the same frame an agency member
  gets (0x14 tagged 99 for a phone that sent heartbeat flag 0x02, else the
  untagged 0x13/0x10/0x00 frame), with the label as the talker name. Same
  RTP header, so the app's duplicate filter works.
* **Console** `{"type":"emergency"}` messages for another agency's unit
  carry the console's own agency in `agency`, the label in `user`, the
  common channel in `channel`, plus `"foreign": true`, `"from_agency"` and
  `"from_agency_name"`. Older consoles ignore the new fields. Console audio
  frames (0xA0) name channel 99 and the console's own agency.
* Server setting `cross_agency_emergency` (config.json, default on).

Older apps, the ATAK plugins, the gateway app, the Pi bridge and older
consoles need no change and are sent nothing they do not already parse.

## 9. What the published Android app (V4.2.0) shows

From the app's source (`EmergencyManager.onServerAlert`, `MainActivity`):

* the alarm (two-tone warble and vibration) once, and the red banner
  "EMERGENCY — Medic1 [Example Fire]" with the common channel's name and
  "Tap to locate" when a position came with it; a high-priority
  notification when the app is in the background;
* the unit's audio on its EMERGENCY row, through Busy / Out of service, with
  the label as the talker;
* Busy / Out of service does not mute the common channel while the
  emergency is active (as for its own agency's);
* "Hide" hides it on that phone only (it removes it from the phone's list:
  a later set rings again, see section 6); the clear removes it. An alert
  the phone never gets the clear for goes away 10 minutes after the last
  set it got.

An app older than the EMERGENCY channel (no heartbeat flag 0x02) plays the
audio as if on its selected channel, as it does for its own agency's.

## 10. Scale

Recipients are worked out per active emergency and cached; an audio frame
costs one map lookup and one send per recipient, never a walk over the
server's clients. The cache is rebuilt only when something it depends on
changed (and every 2 s). Measured (`BenchmarkCrossEmergency*`, a shared
channel with 300 agencies and 600 phones listening): about 0.25 ms per
frame and 2.6 ms per full re-evaluation. There is no cap: "as if in the same
agency" means every phone that has the channel on gets it.

## 11. Not built (possible later)

* An opt-out per mutual-aid link or per shared channel ("emergencies stay
  in the agency"). Today there is only the server-wide switch.
* LMR bridges and Zello channels shared by several agencies, and ad-hoc
  groups with members of a partner agency, as cross-agency channels.
* App: show the unit's agency in the banner apart from the name, and play
  a distinct tone for another agency's emergency.
* Telling a phone that signs in about emergencies that ended while it was
  away (a clear for each, on 99, would be harmless).
* A foreign unit's emergency in the recipient agency's recordings and
  History (today only the unit's own agency records it).

## 12. Shared channels with a linked radio

A shared channel can have an LMR radio linked into it (docs/SHARED_CHANNELS.md
section 13). How that meets emergencies:

**(a) The agency's own emergency LMR bridge.** Unchanged and separate. An
agency admin may pick a bridge for the agency's emergencies (its own, or one
shared with it); the unit's emergency audio goes to that bridge's gateway
within the bridge's transmit policy, once per frame. Linking that bridge into
a shared channel, with transmitting on or off, adds nothing to it and takes
nothing from it: the emergency is never sent a second time through the link.

**(b) An emergency raised on a linked shared channel.** The shared channel is
a common channel for cross-agency emergencies like any other shared channel:
phones and consoles of other agencies that have it on are alerted and hear
the unit on their EMERGENCY row. The unit's emergency audio itself goes to
the EMERGENCY channel, never onto the shared channel, so it never keys the
linked radio, whatever the link's transmit switch says (listen only or not),
even though the shared channel's talkers key that radio with transmit on
(people who may talk there need not be on the bridge's own sharing list).
It reaches a radio only as (a): the unit's own agency's emergency bridge, if
that agency picked one, and only if that bridge's transmit policy allows the
unit's agency or account. The gateway login is never an emergency recipient.

**(c) Radio traffic during an emergency.** The radio's traffic keeps reaching
the shared channel and the bridge's own channel as usual. While emergency
audio holds a radio (a), the one-talker rule holds off everyone else who would
key that radio, from the bridge's channel or a linked shared channel (busy,
named); people on the shared channel whose talk does not go to the radio are
not affected by it.

Tests: `TestRadioLinkEmergencies` in `lmr_shared_link_test.go`.
