/**
 * Keeps zod, which reads the chat app's messages, from trying whether it may
 * compile code. A chat app forbids that, and Firefox reports the attempt as an
 * error. zod tries as soon as a schema is made, so import this before anything
 * that makes one.
 */
import { config } from "zod/v4/core";

config({ jitless: true });
