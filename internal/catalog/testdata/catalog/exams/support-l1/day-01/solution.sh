#!/usr/bin/env bash
set -eu
sed -i "s/^queue=stuck\$/queue=ready/" /etc/exam-fixture/printer.conf
