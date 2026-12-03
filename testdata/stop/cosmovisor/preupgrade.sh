#!/bin/sh

echo $$ > hook-started.tmp && mv hook-started.tmp hook-started
exec sleep 2
