#!/usr/bin/env bash
set -eu
mkdir -p /etc/exam-fixture/spool.d
printf 'queue=stuck\ndriver=old\n' > /etc/exam-fixture/printer.conf
printf 'owner=support\nshift=morning\n' > /etc/exam-fixture/notes.conf
printf 'jobs=3\n' > /etc/exam-fixture/spool.d/queue
