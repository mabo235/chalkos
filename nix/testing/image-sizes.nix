# Size limits in MiB for each test image and the installer, for the image-size check: the store's
# data and its hash tree, which upgrades send, and the UKI. Each was set to about 15% above the
# measured size. Raising one needs a review. The kvm images have the QEMU guest agent, about 6 MiB
# of store.
{
  images = {
    test-metal = {
      storeData = 222;
      hashTree = 1.8;
      uki = 51;
    };
    test-kvm = {
      storeData = 231;
      hashTree = 1.9;
      uki = 51;
    };
  };
  installer = {
    storeData = 222;
    hashTree = 1.8;
    uki = 51;
  };
}
