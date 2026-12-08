// Package stream carries wisp streams (attach, feed, lease, events, topics) over any message-preserving transport.
//
// A [Conn] moves whole encoded frames. [NewPipe] frames messages on a plain byte pipe (an SSH channel, a unix
// socket, a named pipe, the holder protocol); package stream/ws adapts WebSockets; [Pair] connects two ends in
// memory. On top of a Conn:
//
//   - [ReadOpen], [Refuse], and [Serve] are the server side: read the open frame of a raw pipe, refuse a stream with
//     an end frame, or connect a server-side stream (a wisp.Attachment, wisp.Feed, wisp.Lease, wisp.TopicStream, or
//     wisp.EventStream) to the Conn until its end frame.
//   - [Dial] is the client side: it sends the open frame when the transport needs one, waits for ready, and returns
//     a [Client] that implements the wisp stream interfaces over the Conn.
//   - [Relay] passes a stream between two Conns without decoding the frames that flow to the client.
//
// The backpressure building blocks are independent of terminals: [Queue] is a bounded outbound queue that resyncs or
// fails on overflow, [Coalescer] merges state changes per key under a rate limit, and [Ring] keeps discrete events
// for readers that report what they missed. [Watchdog] ends streams whose heartbeats stop.
package stream
