#!/usr/bin/env bash
set -eu
sed -i "s/^driver=old\$/driver=new/" /etc/exam-fixture/printer.conf
