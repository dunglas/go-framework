# Broadcasting

- [Introduction](#introduction)
- [Configuration](#configuration)
    - [Mercure](#mercure)
    - [Mercure's built-in hub](#mercure-built-in-hub)
- [Broadcasting events](#broadcasting-events)
    - [Channels](#channels)
    - [The payload](#the-payload)
    - [Custom broadcasts](#custom-broadcasts)
- [Authorizing subscriptions](#authorizing-subscriptions)
- [Receiving broadcasts](#receiving-broadcasts)
    - [Installing Echo](#installing-echo)
    - [Listening for events](#listening-for-events)
    - [Public and presence channels](#public-and-presence-channels)
    - [Client events](#client-events)
    - [Connection status](#connection-status)
- [Dispatch options](#dispatch-options)
- [One-off broadcasts](#one-off-broadcasts)
- [Queues and transactions](#delivery-and-transactions)
- [Testing](#testing)


<a name="introduction"></a>
## Introduction

In many modern web applications, WebSockets power realtime, live-updating user interfaces. When an order ships, a deploy finishes, or a teammate joins a room, your application can broadcast its [events](events.md) to the browser over a WebSocket connection instead of having the page poll your server for changes.

Imagine a customer keeping their order page open while the warehouse packs their shipment. When the order ships, your application dispatches an `OrderShipped` event, and its listeners email the tracking number. With broadcasting, the same event also reaches the customer's browser so the page displays the tracking number without a refresh.

Laravel publishes broadcast events to a [Reverb](https://reverb.laravel.com) server, which maintains your users' WebSocket connections, or to a [Mercure](#mercure) hub. Each event is published to one or more named channels, and each page subscribes to the channels it needs using Laravel Echo or Inertia's [live props](inertia.md#live-props). Anyone may subscribe to a public channel. Your application authorizes subscriptions to private channels and presence channels, where presence channels also inform subscribers who else is currently subscribed.

<a name="configuration"></a>
## Configuration

The `BROADCAST_CONNECTION` environment variable controls how Laravel publishes broadcasts:

| Connection | Behavior |
| --- | --- |
| `reverb` | Publishes events to a Reverb server. |
| `mercure` | Publishes events to a [Mercure](#mercure) hub. |
| `log` | Writes each broadcast's event name, channels, and payload to the log instead of publishing. New applications use this for local development. |
| `discard` | Drops all broadcasts without logging. Selected when `BROADCAST_CONNECTION` is unset. |

Only a Reverb server or a Mercure hub can sign subscriptions, so with `log` or `discard`, Laravel refuses every subscription to a private or presence channel with a `403`, even when your callback allows it. To try private channels in the browser, run Reverb locally and switch to the `reverb` connection.

To broadcast events to a browser on your machine, you need a running Reverb server. Laravel includes a local Reverb server through the `reverb:start` command. First, switch `BROADCAST_CONNECTION` to `reverb` and choose credentials in your `.env` file. The local Reverb server reads the same `REVERB_APP_ID`, `REVERB_APP_KEY`, and `REVERB_APP_SECRET` variables as the `reverb` broadcast connection, so values like these work for local development without extra setup:

```ini
BROADCAST_CONNECTION=reverb
REVERB_APP_ID=my-app
REVERB_APP_KEY=my-key
REVERB_APP_SECRET=my-secret
REVERB_HOST=localhost
REVERB_PORT=8080
REVERB_SCHEME=http
```

Keep `REVERB_APP_SECRET` on the server. The browser only needs the application key.

Start the local Reverb server with the `reverb:start` command:

```shell
laravel reverb:start
```

To learn more about configuring and running the local server, check out the [WebSockets guide](websockets.md). In production, use Laravel Cloud's managed [Reverb server](https://laravel.com/cloud/docs/resources/websockets) instead of running `reverb:start`.

Laravel delivers broadcasts through your [queue](queues.md). For events to reach the browser locally, your application, a [queue worker](queues.md#running-the-worker), and `laravel reverb:start` all need to be running. Because `laravel dev` starts your application, queue worker, and Vite, run `laravel reverb:start` in a separate terminal alongside `laravel dev`. You may choose a dedicated queue connection or queue name using `BROADCAST_QUEUE_CONNECTION` and `BROADCAST_QUEUE`, which default to your application's default queue connection and queue. If a broadcast needs to reach browsers without waiting for a worker, you may [publish it immediately](#delivery-and-transactions).

<a name="mercure"></a>
### Mercure

Instead of Reverb, you may publish broadcasts to a [Mercure](https://mercure.rocks) hub. Browsers receive updates from the hub over a plain HTTP connection using server-sent events, and Echo's `mercure` connector supports private channels, presence channels, and client events.

Set `BROADCAST_CONNECTION` to `mercure`, then tell Laravel where the hub is and which secret signs its tokens. `MERCURE_JWT_SECRET` must match the hub's publisher and subscriber keys and be at least 32 bytes long:

```ini
BROADCAST_CONNECTION=mercure
MERCURE_URL=http://localhost:3000/.well-known/mercure
MERCURE_JWT_SECRET=a-secret-of-at-least-32-bytes-long
```

When your application reaches the hub on a different address than browsers do, such as a private hostname inside your network, set `MERCURE_URL` to the address your application uses and `MERCURE_PUBLIC_URL` to the address browsers use. The hub must share a registrable domain with your application, such as `hub.example.com` for an application served from `example.com`, because Laravel authorizes subscriptions with a cookie the browser sends to the hub.

To run a hub locally, you may use the official `dunglas/mercure` Docker image. Save the following `compose.yaml` file in your application's root directory. Docker Compose reads `APP_URL` and `MERCURE_JWT_SECRET` from your `.env` file, so the hub trusts the tokens your application signs:

```yaml
services:
  mercure:
    image: dunglas/mercure
    environment:
      SERVER_NAME: ":3000"
      MERCURE_TRUSTED_ISSUERS: ${APP_URL}
      MERCURE_PUBLISHER_JWT_KEY: ${MERCURE_JWT_SECRET}
      MERCURE_SUBSCRIBER_JWT_KEY: ${MERCURE_JWT_SECRET}
      MERCURE_EXTRA_DIRECTIVES: |
        anonymous
        subscriptions
        cookie_name mercure_access_token
        cors_origins ${APP_URL}
        publish_origins ${APP_URL}
    ports:
      - "3000:3000"
```

Then start the hub alongside `laravel dev`:

```shell
docker compose up mercure
```

Browse your application at the host of your `APP_URL`, such as `http://localhost:8000`, rather than `http://127.0.0.1:8000`: browsers only send the hub's cookie to the host it was set for.

The extra directives let guests subscribe to public channels, enable the subscriptions API that presence channels rely on, name the cookie your application sets over plain HTTP, and allow your application's pages to subscribe and send client events. The [prebuilt `mercure` binary](https://mercure.rocks/docs/getting-started/installation) reads the same environment variables, and the [Mercure quickstart](https://mercure.rocks/docs/getting-started/quickstart) walks through the hub itself. In production, serve the hub over HTTPS and set `MERCURE_TRUSTED_ISSUERS` to your application's URL, as described in Mercure's [deployment guide](https://mercure.rocks/docs/deployment/docker).

<a name="mercure-built-in-hub"></a>
### Mercure's built-in hub

Instead of running a separate hub, your application may serve one itself. Install the `mercurehub` package in your application's options:

```go
import "go.laravel.com/broadcast/mercurehub"

laravel.Options{
    // ...
    Packages: []laravel.Package{mercurehub.Package{}},
}
```

The hub answers at `/.well-known/mercure` under your `APP_URL`, and signs and verifies its tokens with `MERCURE_JWT_SECRET`. It ignores `MERCURE_URL` and `MERCURE_PUBLIC_URL`. Your HTTP server hands broadcasts to the hub directly, while queue workers and commands publish to it over HTTP, so they must reach your application at its `APP_URL`.

The built-in hub runs inside one server: to run several instances of your application, use a separate hub. Each browser keeps a connection open to it, which counts against `SERVER_MAX_CONNECTIONS` (8,192 by default).

Like Mercure's own hub, the built-in hub keeps a history of the latest broadcasts in your storage directory, so a browser that reconnects receives the ones it missed. Browsers reconnect at least every five minutes, since the hub closes each stream when its cookie expires. The hub keeps the latest 10,000 updates by default, counting the ones it publishes when a browser subscribes or leaves, and writes each one to disk before sending it. Only one process at a time can use the history: while another server of your application holds it, such as during a deploy, the hub answers with a `503` and retries after a few seconds. You may keep more broadcasts, or none, which also stops the hub from writing to disk:

```go
mercurehub.Package{History: 10_000} // or -1 to keep none
```

The built-in hub embeds [Mercure](https://mercure.rocks), licensed under the AGPL-3.0 with the [Mercure Library Exception](https://github.com/dunglas/mercure/blob/v1.1.8/COPYRIGHT), which lets you embed it in an application under any license. The exception does not cover a hub that you offer to third parties for their own applications. When you distribute your application's binary, ship it with a notice that names the module, its exact version, and a link to its source:

```text
This software includes github.com/dunglas/mercure v1.1.8, licensed under the
AGPL-3.0 with the Mercure Library Exception. Its source code is available at
https://github.com/dunglas/mercure/tree/v1.1.8.
```

In the browser, Echo's Mercure connector does not need `pusher-js`:

```shell
npm install @laravel/echo-react laravel-echo
```

Expose the hub's address to Vite in your `.env` file, then configure Echo with the `mercure` broadcaster in `resources/js/app.tsx`. When you set `MERCURE_PUBLIC_URL`, expose it instead of `MERCURE_URL`, and with the built-in hub, expose `${APP_URL}/.well-known/mercure`:

```ini
VITE_MERCURE_URL="${MERCURE_URL}"
```

```js
import { configureEcho } from '@laravel/echo-react';

configureEcho({
    broadcaster: 'mercure',
    host: import.meta.env.VITE_MERCURE_URL,
    namespace: false,
});
```

Your [channel definitions](#authorizing-subscriptions) and Echo listeners work unchanged. Echo authorizes all of the page's channels in a single request, and your application answers with a short-lived cookie that grants access to the channels it allowed. Because browsers limit a cookie to 4 KB, one page may join around 20 private channels at once with client events enabled, or twice as many without. Past that limit, authorization fails with an error instead of granting channels the browser would never use. Encrypted private channels are not supported with Mercure.

<a name="broadcasting-events"></a>
## Broadcasting events

Any [event](events.md#defining-events) can be broadcast by giving it a `BroadcastOn` method that returns its channels. For example, this `OrderShipped` event in your application's `events` package broadcasts on a private channel for its order:

```go
package events

import (
	"fmt"

	"go.laravel.com/broadcast"
)

type OrderShipped struct {
	OrderID        int64  `json:"order_id"`
	TrackingNumber string `json:"tracking_number"`
	InternalNote   string `json:"-"`
}

func (e OrderShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID))}
}
```

Dispatch the event as you normally would, for example from the handler that marks the order as shipped:

```go
package orders

import (
	"go.laravel.com/event"
	"go.laravel.com/web"

	"app/events"
)

func Ship(r *web.Request) *web.Response {
	// Ship the order...

	err := event.Dispatch(r, events.OrderShipped{
		OrderID:        42,
		TrackingNumber: "TRACK-123",
		InternalNote:   "Packed by warehouse B",
	})
	if err != nil {
		return web.Fail(err)
	}

	return web.NoContent()
}
```

This publishes an `OrderShipped` event to the `private-orders.42` channel with `order_id` and `tracking_number` in its payload. Any [listeners](events.md#defining-listeners) registered for the event still run as usual. Laravel broadcasts the event before it runs the listeners, and a failed broadcast doesn't stop them, so a Reverb outage doesn't cost the customer their tracking email. `event.Dispatch` still returns the broadcast's error, joined with any listener's.

<a name="channels"></a>
### Channels

Use `broadcast.Public`, `broadcast.Private`, or `broadcast.Presence` to choose each channel's visibility. Each takes the channel's name without the `private-` or `presence-` prefix. To broadcast on multiple channels, such as the order's own channel, its customer's channel, and a public shipping board, return each of them:

```go
type OrderShipped struct {
	OrderID int64 `json:"order_id"`
	UserID  int64 `json:"user_id"`
}

func (e OrderShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{
		broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID)),
		broadcast.Private(fmt.Sprintf("users.%d", e.UserID)),
		broadcast.Public("shipping"),
	}
}
```

Use private channels for user-specific or order-specific updates, since anyone can subscribe to a public channel. Separate the parts of a channel's name with dots (`orders.42`), since a name may only contain letters, digits, and `_ - = @ , . ;`.

<a name="the-payload"></a>
### The payload

Laravel builds the broadcast payload from the event's JSON encoding, so the event's `json` tags decide what the browser receives. A tag renames a field, `json:"-"` omits it, and unexported fields are never sent:

```go
type OrderShipped struct {
	OrderID        int64  `json:"order_id"`
	TrackingNumber string `json:"trackingNumber"`
	Warehouse      string `json:"-"`
	internalNote   string
}
```

In this example, `order_id` and `trackingNumber` are sent to the browser, while `Warehouse` and `internalNote` are omitted.

Every subscriber on the channel receives the same payload, so only include data that every authorized subscriber is allowed to see.

<a name="custom-broadcasts"></a>
### Custom broadcasts

Sometimes the event's fields aren't the right payload, or you want to broadcast only under certain conditions. Laravel looks for a few optional methods on the event: `BroadcastWith` returns the payload, `BroadcastAs` returns the event name, and `BroadcastWhen` returns `false` to skip broadcasting:

```go
package events

import (
	"fmt"

	"go.laravel.com/broadcast"
)

type OrderUpdated struct {
	OrderID int64
	Status  string
	Notify  bool
}

func (e OrderUpdated) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID))}
}

func (e OrderUpdated) BroadcastWith() any {
	return map[string]any{"id": e.OrderID, "status": e.Status}
}

func (e OrderUpdated) BroadcastAs() string {
	return "order.updated"
}

func (e OrderUpdated) BroadcastWhen() bool {
	return e.Notify
}
```

`BroadcastWith` must return a value that encodes as a JSON object. When `BroadcastWhen` returns `false`, or `BroadcastOn` returns no channels, Laravel skips the broadcast while still running the event's listeners. By default, an event broadcasts under its type's name (like `OrderUpdated`). When [listening for events](#listening-for-events) in Echo, prefix any custom name containing dots with a leading dot (`'.order.updated'`).

To push updated values to Inertia's live props, give the event a `BroadcastProps` method, as covered in the [Inertia guide](inertia.md#broadcast-new-values). The props travel with the payload, so every subscriber receives them too.

<a name="authorizing-subscriptions"></a>
## Authorizing subscriptions

Before a browser can subscribe to a private or presence channel, Echo sends an authorization request to your application to verify that the current user may listen. New applications register their channels in `routes/channels.go`, which `bootstrap/app.go` passes as `Routes.Channels` to serve Echo's requests at `POST /broadcasting/auth`. Each channel pairs a pattern with an authorization callback that receives the request, so the callback may read the signed-in user and the channel's parameters as a [handler](handlers.md) would.

For example, suppose your application has an `Order` [model](models.md) and each user has a `TeamID` field. The following channel definitions allow users to subscribe to their own orders and to their team's presence channel:

```go
package routes

import (
	"strconv"

	"go.laravel.com/broadcast"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"app/models"
)

func Channels(channel *routing.Channels) {
	channel.Private("orders.{order}", order)
	channel.Presence("teams.{team}", team)
}

func order(r *web.Request, user *models.User) (bool, error) {
	order, err := model.FromRoute[models.Order](r, "order")
	if err != nil {
		return false, err
	}

	return order.UserID == user.ID, nil
}

func team(r *web.Request, user *models.User) (*broadcast.Member, error) {
	if strconv.FormatInt(user.TeamID, 10) != r.PathValue("team") {
		return nil, nil
	}

	return &broadcast.Member{
		ID:   strconv.FormatInt(user.ID, 10),
		Info: map[string]any{"id": user.ID, "name": user.Name},
	}, nil
}
```

Laravel rejects unauthenticated guests with a `403` before running your callback, so `user` is never `nil`. A private channel callback returns `true` to authorize the subscription or `false` to deny it. A presence channel callback returns a `*broadcast.Member` with the member data visible to other subscribers on the channel, or `nil` to deny the subscription. Only include member fields that every subscriber on the channel may see, and take them from the signed-in user, never from the request's input.

Channel patterns omit the `private-` or `presence-` prefix, and each `{parameter}` matches a single dot-separated segment, which the callback reads with `r.PathValue` or binds to a model with `model.FromRoute`. Browsers cannot subscribe to any private or presence channel that has not been registered.

If a callback returns an error that would respond with a `401`, `403`, or `404` (from `auth.Authorize` or a missing model, for example), Laravel rejects the subscription with a `403` rather than redirecting to a login page. Any other error fails the request as it would fail a handler. The browser only learns that it was refused, so Laravel logs the reason along with the channel's name.

New applications include a sample `example-channel` in `routes/channels.go` that authorizes any signed-in user; replace it with your own channels. For a channel authenticated without a user model (such as a signed checkout token, or a reusable [package](packages.md#routes) that doesn't know the application's user type), use `channel.PrivateRequest` or `channel.PresenceRequest`, which pass only `*web.Request` and leave guest checks to your callback.

<a name="receiving-broadcasts"></a>
## Receiving broadcasts

In the browser, [Laravel Echo](https://github.com/laravel/echo) subscribes to channels and listens for events. Echo provides React hooks that integrate cleanly with Laravel's React frontend.

If a page only needs to reload or update its Inertia props when an event arrives, use [live props](inertia.md#live-props) instead of writing Echo listeners by hand.

<a name="installing-echo"></a>
### Installing Echo

Reverb speaks the Pusher protocol, so install Echo's React package alongside `laravel-echo` and `pusher-js`:

```shell
npm install @laravel/echo-react laravel-echo pusher-js
```

Echo reads the Reverb server's address from Vite's environment variables. Your application's `.env` file exposes these values to Vite so the browser can connect (sharing only the application key, never the secret):

```ini
VITE_REVERB_APP_KEY="${REVERB_APP_KEY}"
VITE_REVERB_HOST="${REVERB_HOST}"
VITE_REVERB_PORT="${REVERB_PORT}"
VITE_REVERB_SCHEME="${REVERB_SCHEME}"
```

Next, configure Echo once at the top of `resources/js/app.tsx`:

```js
import { configureEcho } from '@laravel/echo-react';

configureEcho({
    broadcaster: 'reverb',
    namespace: false,
});
```

By default, Echo prefixes event names with `App.Events`, which Laravel's events do not use. Setting `namespace: false` disables that prefix so you can listen for events by the exact name they broadcast with, like `'OrderShipped'`.

Finally, rebuild your assets with `npm run build`, or run `laravel dev` during local development.

<a name="listening-for-events"></a>
### Listening for events

Call `useEcho` in a component with the channel name, event name, and a callback. Echo authorizes the private channel subscription automatically and leaves the channel when the component unmounts:

```js
import { useEcho } from '@laravel/echo-react';

export function OrderStatus({ order }) {
    useEcho(`orders.${order.id}`, 'OrderShipped', (event) => {
        console.log(event.tracking_number);
    });

    // ...
}
```

The callback receives the event's payload. To listen for multiple events on the same channel, pass an array of event names:

```js
useEcho(`orders.${order.id}`, ['OrderShipped', 'OrderCancelled'], (event) => {
    console.log(event.order_id);
});
```

In TypeScript, pass a type parameter to type the event payload:

```ts
type OrderShippedPayload = {
    order_id: number;
    tracking_number: string;
};

useEcho<OrderShippedPayload>(`orders.${order.id}`, 'OrderShipped', (event) => {
    console.log(event.tracking_number);
});
```

`useEcho` also returns helpers to pause listening, resume listening, or leave the channel early:

```js
const { stopListening, listen, leaveChannel } = useEcho(
    `orders.${order.id}`,
    'OrderShipped',
    (event) => {
        console.log(event.tracking_number);
    },
);

// Stop listening without leaving the channel...
stopListening();

// Start listening again...
listen();

// Leave the channel...
leaveChannel();
```

> [!WARNING]
> Even with `namespace: false`, Echo converts dots inside an event name into backslashes. Prefix any event name that contains dots with a leading dot (like `'.order.updated'` or `'.export.progress'`) so Echo uses the name as written.

<a name="public-and-presence-channels"></a>
### Public and presence channels

`useEcho` subscribes to private channels by default. To subscribe to a public channel, use `useEchoPublic`:

```js
import { useEchoPublic } from '@laravel/echo-react';

useEchoPublic('deploys', 'DeployFinished', (event) => {
    console.log(event.environment);
});
```

Presence channels also track who is currently subscribed. Subscribe with `useEchoPresence`, then attach `here`, `joining`, and `leaving` callbacks to the channel. `here` receives the list of members already present, while `joining` and `leaving` receive a single member as users arrive or depart. Each member object is the `Info` returned by your channel authorization callback:

```js
import { useEffect, useState } from 'react';
import { useEchoPresence } from '@laravel/echo-react';

export function TeamMembers({ team }) {
    const [members, setMembers] = useState([]);
    const { channel } = useEchoPresence(`teams.${team.id}`);

    useEffect(() => {
        channel()
            ?.here((members) => setMembers(members))
            .joining((member) => setMembers((members) => [...members, member]))
            .leaving((member) =>
                setMembers((members) =>
                    members.filter((other) => other.id !== member.id),
                ),
            );
    }, [channel]);

    return members.map((member) => <span key={member.id}>{member.name}</span>);
}
```

<a name="client-events"></a>
### Client events

Sometimes a browser needs to notify other browsers directly without hitting your application server, like showing a "typing" indicator. Send client events through Reverb with `whisper` and receive them with `listenForWhisper`. Client events work on private and presence channels:

```js
import { useEffect } from 'react';
import { useEchoPresence } from '@laravel/echo-react';

export function MessageBox({ team, user }) {
    const { channel } = useEchoPresence(`teams.${team.id}`);

    useEffect(() => {
        channel()?.listenForWhisper('typing', (event) => {
            console.log(`${event.name} is typing...`);
        });
    }, [channel]);

    const typing = () => channel()?.whisper('typing', { name: user.name });

    return <textarea onChange={typing} />;
}
```

<a name="connection-status"></a>
### Connection status

To display whether the browser is connected to Reverb, call `useConnectionStatus`. It returns `connected`, `connecting`, `reconnecting`, `disconnected`, or `failed`:

```js
import { useConnectionStatus } from '@laravel/echo-react';

export function ConnectionIndicator() {
    const status = useConnectionStatus();

    return <div>Connection: {status}</div>;
}
```

<a name="dispatch-options"></a>
## Dispatch options

Often, the browser that triggered an action already reflects the change and doesn't need to receive the broadcast. To exclude the current user's browser tab, dispatch the event with the context that `broadcast.ToOthers` returns:

```go
import (
	"go.laravel.com/broadcast"
	"go.laravel.com/event"
)

err := event.Dispatch(broadcast.ToOthers(r), events.OrderShipped{
	OrderID:        42,
	TrackingNumber: "TRACK-123",
	InternalNote:   "Packed by warehouse B",
})
```

`ToOthers` reads the socket ID from the request's `X-Socket-ID` header and excludes only that browser tab, leaving the user's other open tabs subscribed. If the request carries no socket ID, `ToOthers` does not exclude anyone.

To send the socket ID on every Inertia request, tell Inertia to read it from Echo in `resources/js/app.tsx`:

```js
import { socketId } from '@inertiajs/react';
import { configureEcho, echo } from '@laravel/echo-react';

configureEcho({
    broadcaster: 'reverb',
    namespace: false,
});

socketId.resolveUsing(() => echo().socketId());
```

When making requests with `fetch`, read the socket ID from Echo's `useSocketId` hook and pass it in the `X-Socket-ID` header. Outside a request (inside a queued job, for example), you may exclude a specific socket directly with `broadcast.ExceptSocket(ctx, "123.456")`.

An event may also choose how its broadcast travels by defining these optional methods:

| Method | Effect |
| --- | --- |
| `BroadcastVia() string` | Publishes through the named connection in `cfg.Broadcasting.Connections`. |
| `BroadcastQueue() (connection, queue string)` | Delivers the broadcast through the given queue connection or queue. An empty string keeps the default. |

For example, this event keeps its broadcasts on a queue of their own, so a busy feed doesn't hold up your application's other jobs:

```go
func (OrderShipped) BroadcastQueue() (connection, queue string) {
	return "", "broadcasts"
}
```

<a name="one-off-broadcasts"></a>
## One-off broadcasts

Some messages don't warrant a dedicated event type, such as progress updates from a long-running export. You may publish directly to a channel by passing the channel, an event name, and a payload to `broadcast.Send`. For example, a [job](queues.md) exporting a report can broadcast its progress using its `ExportID`:

```go
package jobs

import (
	"context"
	"fmt"

	"go.laravel.com/broadcast"
)

type ExportReport struct {
	ExportID int64
}

func (j ExportReport) Handle(ctx context.Context) error {
	// Export the first rows...

	return broadcast.Send(
		ctx,
		broadcast.Private(fmt.Sprintf("exports.%d", j.ExportID)),
		"export.progress",
		map[string]any{"percent": 75},
	)
}
```

The payload must encode as a JSON object. `Send` delivers through the queue as broadcast events do, while `SendNow` publishes immediately. Both leave out a browser when you pass them the context that `ToOthers` or `ExceptSocket` returns. To choose a connection or queue, start with `broadcast.Via`, `broadcast.OnConnection`, or `broadcast.OnQueue` (for example, `broadcast.OnQueue("exports").Send(...)`). Because the event name above contains dots, listen for it in Echo with a leading dot: `'.export.progress'`.

One-off broadcasts do not dispatch an application event, so no listeners run.

<a name="delivery-and-transactions"></a>
## Queues and transactions

Dispatching a broadcast event prepares its channels and payload, then pushes a job onto your queue to publish them. If Reverb is temporarily unreachable, the job retries automatically. If Reverb rejects the broadcast (for an invalid `REVERB_APP_SECRET`, for example), the job fails immediately with Reverb's error message. Inside a [database transaction](database.md#transactions), the broadcast waits until the outermost transaction commits, and a rollback discards it so browsers never receive updates for rolled-back data:

```go
err := db.Transaction(r, func(ctx context.Context) error {
	_, err := db.Table("orders").
		Where("id", "=", 42).
		Update(ctx, db.Values{"status": "shipped"})
	if err != nil {
		return err
	}

	return event.Dispatch(ctx, events.OrderShipped{OrderID: 42})
})
```

To publish without using the queue, give the event a `BroadcastNow` method that returns `true`. Dispatching then publishes right away and returns any Reverb error directly. Inside a transaction, the broadcast still waits for the commit. If it fails then, the data stays committed, and `db.Transaction` reports the error as a `*db.AfterCommitError` rather than returning it:

```go
func (OrderShipped) BroadcastNow() bool {
	return true
}
```

Most applications should leave broadcasting on the queue so a Reverb outage doesn't fail incoming requests. Reach for `BroadcastNow` only when an update must reach browsers without waiting for a queue worker.

<a name="testing"></a>
## Testing

Call `broadcasttest.New` with your test's client to record broadcasts in memory instead of queueing or publishing them. The event's listeners still run as normal:

```go
package feature_test

import (
	"testing"

	"go.laravel.com/broadcast"
	"go.laravel.com/broadcasttest"

	"app/events"
	"app/tests"
)

func TestShippingAnOrderBroadcastsIt(t *testing.T) {
	client := tests.New(t)
	broadcasts := broadcasttest.New(client)

	client.Post("/orders/42/ship", nil).AssertNoContent()

	broadcasts.AssertBroadcasted(func(_ events.OrderShipped, b broadcasttest.Broadcast) bool {
		return b.Channels[0] == broadcast.Private("orders.42") &&
			b.Payload()["tracking_number"] == "TRACK-123" &&
			b.Payload()["InternalNote"] == nil
	})
}
```

The function receives the event and its `Broadcast`, which holds the channels and payload that subscribers would have received. `Payload` decodes the payload into a `map[string]any` (where JSON numbers decode as `float64`), or call `b.JSON[T]()` to decode it into a typed struct. The broadcast fake also provides `AssertBroadcastedTimes`, `AssertNotBroadcasted`, and `AssertNothingBroadcasted`, and `AssertBroadcasted` may be called with only the event's type: `broadcasts.AssertBroadcasted[events.OrderShipped]()`. To inspect a one-off broadcast, look it up by event name:

```go
progress := broadcasts.Named("export.progress")
if len(progress) != 1 || progress[0].Payload()["percent"] != 75.0 {
	t.Errorf("the export's progress was broadcast as %v", progress)
}
```

An [event fake](events.md#testing-events) records the event without broadcasting it, so use `broadcasttest.New` on its own when testing broadcasts. If the test also fakes the [queue](queues.md#testing), install the broadcast fake too, since the queue fake would otherwise hold each broadcast's job without running it.
