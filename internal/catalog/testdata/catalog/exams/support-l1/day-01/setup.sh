#!/usr/bin/env bash
set -eu
mkdir -p /etc/exam-fixture
printf 'queue=stuck\ndriver=old\n' > /etc/exam-fixture/printer.conf
