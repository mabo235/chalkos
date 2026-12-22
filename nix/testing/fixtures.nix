# The images that the checks and the documentation evaluate but do not boot: plain, without a
# flavor, on metal and as a container, and examples, with the Rack and Hardware extensions of
# examples/extensions. They come from one call of mkImages, so each is only evaluated once.
{ self }:
self.lib.mkImages {
  images = [
    {
      name = "plain-metal";
      platform = "metal";
    }
    {
      name = "plain-container";
      platform = "container";
    }
    {
      name = "examples-metal";
      platform = "metal";
      modules = [ ../../examples/extensions ];
    }
  ];
}
