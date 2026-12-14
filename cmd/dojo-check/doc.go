// Command dojo-check runs an exam variant's checks against a detached disk mounted read-only under
// /evidence (section 3.14, R73 to R76). It drops privilege first, reads one request on stdin and prints
// one answer. Linux only.
//
// Exit codes: 0 an answer was printed, 1 the request was refused, 2 the privilege drop failed, 3 the
// watchdog or an internal error.
package main
