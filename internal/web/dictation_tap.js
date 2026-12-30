// The microphone's samples, handed to dictation.js as they come (an AudioWorklet).
class Tap extends AudioWorkletProcessor {
  process(inputs) {
    const c = inputs[0] && inputs[0][0];
    if (c) this.port.postMessage(c.slice(0));
    return true;
  }
}
registerProcessor("tap", Tap);
